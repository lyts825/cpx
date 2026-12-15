package toolchain

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"cpx/internal/platform"
)

func install(ctx context.Context, metadata *index, destination string, hasDest bool, progress func(InstallEvent)) error {
	started := time.Now()
	data, err := metadata.payload(ctx)
	if err != nil {
		return err
	}
	if err := authenticate(ctx, data, metadata.release.digest, "archive", maxBundleSize); err != nil {
		return untrusted(ctx, err)
	}
	tree, err := readTree(ctx, metadata)
	if err != nil {
		return untrusted(ctx, err)
	}
	if progress != nil {
		if metadata.release.archive == "" || metadata.source.Location != "" {
			emit := progress
			progress = func(e InstallEvent) { e.External = true; emit(e) }
		}
		progress(InstallEvent{Target: metadata.Target, Flavor: metadata.Flavor, Total: len(tree.entries)})
	}
	work := destination + ".pending"
	if err := platform.RemoveAll(work); err != nil {
		return err
	}
	if err := platform.CreateReleaseDirectory(work); err != nil {
		return err
	}
	defer platform.RemoveAll(work)
	root, err := os.OpenRoot(work)
	if err != nil {
		return err
	}
	if err := errors.Join(extract(ctx, root, tree, metadata, data, progress), root.Close()); err != nil {
		return untrusted(ctx, err)
	}
	if err := platform.WriteFile(filepath.Join(work, leaseName), []byte(metadata.release.digest+"\n"), 0o600); err != nil {
		return err
	}
	if err := platform.WriteFile(filepath.Join(work, readyName), []byte(metadata.release.digest+"\n"), 0o600); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := platform.PublishDirectory(work, destination, destination+".previous", hasDest); err != nil {
		return err
	}
	if progress != nil {
		progress(InstallEvent{Target: metadata.Target, Flavor: metadata.Flavor, Done: true, Files: len(tree.entries), Total: len(tree.entries), Duration: time.Since(started)})
	}
	return nil
}

func untrusted(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %v", ErrUntrusted, err)
}

func extract(ctx context.Context, root *os.Root, tree *treeIndex, metadata *index, data string, progress func(InstallEvent)) error {
	decoder, err := openZstd(data, maxExpandedSize, 2)
	if err != nil {
		return err
	}
	defer decoder.Close()
	stream := &boundedStream{ctx: ctx, source: decoder, limit: maxExpandedSize}
	archive := tar.NewReader(stream)
	critical := make(map[string]criticalFile, len(metadata.CriticalFiles))
	for name, file := range metadata.CriticalFiles {
		critical[file.target(name)] = file
	}
	installer := materializer{root: root, buffer: make([]byte, 128<<10)}
	defer installer.closeParent()
	// Windows spends most of the install opening and closing thousands of
	// small headers. Overlap that work with the single ordered archive reader.
	// Keep large members streamed and the outstanding buffers bounded.
	var queue chan installFile
	var workers sync.WaitGroup
	if runtime.GOOS == "windows" && len(tree.entries) >= 128 {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		n := min(8, runtime.GOMAXPROCS(0))
		queue = make(chan installFile, 2*n)
		for range n {
			workers.Go(func() {
				writer := materializer{root: root, buffer: make([]byte, 128<<10)}
				defer writer.closeParent()
				for item := range queue {
					if ctx.Err() != nil {
						return
					}
					if err := writer.writeFile(bytes.NewReader(item.data), item.entry, critical[item.entry.Path]); err != nil {
						cancel(fmt.Errorf("extract %q: %w", item.entry.Path, err))
						return
					}
				}
			})
		}
		defer func() {
			if queue != nil {
				close(queue)
				workers.Wait()
			}
		}()
	}
	lastReport := time.Now()
	for i, entry := range tree.entries {
		header, err := archive.Next()
		if err != nil {
			return fmt.Errorf("read archive member %q: %w", entry.Path, err)
		}
		if !matchMember(header, entry) {
			return fmt.Errorf("tar member %q does not match the toolchain index entry %q", header.Name, entry.Path)
		}
		native := filepath.FromSlash(entry.Path)
		switch entry.Type {
		case treeDir:
			if err := root.Mkdir(native, 0o755); err != nil {
				return err
			}
		case treeFile:
			if queue != nil && entry.Size <= 512<<10 {
				data := make([]byte, entry.Size)
				if _, err := io.ReadFull(archive, data); err != nil {
					return fmt.Errorf("read %q: %w", entry.Path, err)
				}
				select {
				case queue <- installFile{entry, data}:
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			} else if err := installer.writeFile(archive, entry, critical[entry.Path]); err != nil {
				return fmt.Errorf("extract %q: %w", entry.Path, err)
			}
		}
		if progress != nil && (i+1)%200 == 0 && time.Since(lastReport) >= 150*time.Millisecond {
			lastReport = time.Now()
			progress(InstallEvent{Target: metadata.Target, Flavor: metadata.Flavor, Files: i + 1, Total: len(tree.entries)})
		}
	}
	if queue != nil {
		close(queue)
		workers.Wait()
		queue = nil
		if err := context.Cause(ctx); err != nil {
			return err
		}
	}
	final := tree.entries[len(tree.entries)-1]
	if err := checkTarEnd(archive, stream, final.Size); err != nil {
		return err
	}
	// Create links only after authenticating their regular files and paths.
	for _, entry := range tree.entries {
		native := filepath.FromSlash(entry.Path)
		switch entry.Type {
		case treeSymlink:
			if err := root.Symlink(filepath.FromSlash(entry.Link), native); err != nil {
				return err
			}
			info, err := root.Lstat(native)
			if err != nil {
				return err
			}
			if err := verifyMember(root, entry, info); err != nil {
				return err
			}
		case treeHardlink:
			if err := root.Link(filepath.FromSlash(entry.Link), native); err != nil {
				return err
			}
		}
	}
	for i := len(tree.entries) - 1; i >= 0; i-- {
		entry := tree.entries[i]
		if entry.Type != treeDir || runtime.GOOS == "windows" && entry.Mode&0o200 != 0 {
			continue
		}
		if err := root.Chmod(filepath.FromSlash(entry.Path), os.FileMode(entry.Mode)); err != nil {
			return err
		}
	}
	return nil
}

func matchMember(header *tar.Header, entry member) bool {
	for key := range header.PAXRecords {
		if key != "path" && key != "linkpath" {
			return false
		}
	}
	if header.Format != tar.FormatUSTAR && header.Format != tar.FormatPAX ||
		header.Uid != 0 || header.Gid != 0 || !header.ModTime.Equal(time.Unix(0, 0)) ||
		header.Mode != int64(entry.Mode) || header.Size != entry.Size || header.Linkname != entry.Link {
		return false
	}
	name := header.Name
	var kind byte
	switch entry.Type {
	case treeDir:
		name = strings.TrimSuffix(name, "/")
		kind = tar.TypeDir
	case treeFile:
		kind = tar.TypeReg
	case treeSymlink:
		kind = tar.TypeSymlink
	case treeHardlink:
		kind = tar.TypeLink
	}
	return name == entry.Path && header.Typeflag == kind
}

func checkTarEnd(archive *tar.Reader, stream *boundedStream, lastSize int64) error {
	before := stream.size
	if entry, err := archive.Next(); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected tar member %q after the indexed entries", entry.Name)
		}
		return err
	}
	const blockSize = 512
	pad := (blockSize - lastSize%blockSize) % blockSize
	if stream.size-before != pad+2*blockSize {
		return fmt.Errorf("toolchain tar is missing its complete end marker")
	}
	// tarfile may pad to a standard 10 KiB record. Consume through the Zstd
	// checksum and require that any bytes after the TAR terminator are zero.
	var tail [20*blockSize + 1]byte
	n, err := io.ReadFull(stream, tail[:])
	if err != io.EOF && err != io.ErrUnexpectedEOF {
		if err == nil {
			return fmt.Errorf("excessive padding after toolchain tar")
		}
		return err
	}
	if stream.err != io.EOF {
		return fmt.Errorf("incomplete toolchain compression stream: %w", stream.err)
	}
	for _, b := range tail[:n] {
		if b != 0 {
			return fmt.Errorf("nonzero padding after toolchain tar")
		}
	}
	return nil
}

type installFile struct {
	entry member
	data  []byte
}

type materializer struct {
	root       *os.Root
	parent     *os.Root
	parentName string
	buffer     []byte
}

func (m *materializer) closeParent() {
	if m.parent != nil {
		_ = m.parent.Close()
		m.parent = nil
	}
}

func (m *materializer) writeFile(reader io.Reader, entry member, critical criticalFile) error {
	name := filepath.FromSlash(entry.Path)
	dir, base := filepath.Dir(name), filepath.Base(name)
	parent := m.root
	if dir != "." {
		if m.parent == nil || m.parentName != dir {
			m.closeParent()
			if opened, err := m.root.OpenRoot(dir); err != nil {
				return err
			} else {
				m.parent, m.parentName = opened, dir
			}
		}
		parent = m.parent
	}
	file, err := parent.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = copyVerified(reader, file, entry, critical, m.buffer)
	if err == nil && runtime.GOOS != "windows" {
		err = file.Chmod(os.FileMode(entry.Mode))
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if runtime.GOOS == "windows" && entry.Mode&0o200 == 0 {
		return parent.Chmod(base, os.FileMode(entry.Mode))
	}
	return nil
}

func copyVerified(in io.Reader, out io.Writer, entry member, critical criticalFile, buffer []byte) error {
	digest := sha256.New()
	var sink io.Writer = digest
	if out != nil {
		sink = io.MultiWriter(out, digest)
	}
	if len(critical.Chunks) > 1 {
		// A one-chunk digest is the full member digest, checked when reading
		// the index. Larger critical members carry independent chunk digests.
		chunkHash := sha256.New()
		for i, want := range critical.Chunks {
			size := min(chunkSize, entry.Size-int64(i)*chunkSize)
			n, err := io.CopyBuffer(io.MultiWriter(sink, chunkHash), io.LimitReader(in, size), buffer)
			if err != nil {
				return err
			}
			if n != size || hex.EncodeToString(chunkHash.Sum(nil)) != want {
				return fmt.Errorf("critical file SHA-256 mismatch at offset %d", int64(i)*chunkSize)
			}
			chunkHash.Reset()
		}
		var extra [1]byte
		if _, err := io.ReadFull(in, extra[:]); err != io.EOF {
			return fmt.Errorf("unexpected bytes after critical file data: %v", err)
		}
	} else {
		n, err := io.CopyBuffer(sink, io.LimitReader(in, entry.Size+1), buffer)
		if err != nil {
			return err
		}
		if n != entry.Size {
			return fmt.Errorf("size mismatch")
		}
	}
	if hex.EncodeToString(digest.Sum(nil)) != entry.SHA256 {
		return fmt.Errorf("SHA-256 mismatch")
	}
	return nil
}
