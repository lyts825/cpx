package registry

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	maxSparsePortInput    = 256 << 20
	maxSparsePortDecoded  = 192 << 20
	maxSparsePortOutput   = 128 << 20
	maxSparsePortFile     = 64 << 20
	maxSparsePortManifest = 1 << 20
	maxSparsePortEntries  = 16 << 10
	sparsePortWindow      = 8 << 20
)

// packSparsePort writes the deterministic transfer representation of a recipe
// whose logical tree is already pinned by the registry index.
func packSparsePort(ctx context.Context, w io.Writer, dir, expectedTree string) (string, error) {
	if !validDigest(expectedTree) {
		return "", fmt.Errorf("invalid recipe tree SHA-256 %q", expectedTree)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	hash := sha256.New()
	encoder, err := zstd.NewWriter(io.MultiWriter(w, hash), zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderLevel(zstd.SpeedBetterCompression), zstd.WithWindowSize(sparsePortWindow), zstd.WithEncoderCRC(true))
	if err != nil {
		return "", err
	}
	archive := tar.NewWriter(encoder)
	contents := newSparsePortTree()
	err = fs.WalkDir(root.FS(), ".", func(name string, file fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil || name == "." {
			return err
		}
		header := tar.Header{Name: name, Format: tar.FormatPAX}
		if file.IsDir() {
			header.Name += "/"
			header.Typeflag, header.Mode = tar.TypeDir, 0o755
			if err := contents.add(name, treeEntry{Kind: directoryEntry}, 0); err != nil {
				return err
			}
			return archive.WriteHeader(&header)
		}
		if !file.Type().IsRegular() {
			return fmt.Errorf("unsupported recipe entry %q", name)
		}
		return packSparsePortFile(ctx, root, file, archive, &header, contents)
	})
	if err == nil {
		err = contents.verify(expectedTree)
	}
	if err == nil {
		err = archive.Close()
	}
	if err := errors.Join(err, encoder.Close(), ctx.Err()); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func packSparsePortFile(ctx context.Context, root *os.Root, entry fs.DirEntry, archive *tar.Writer, header *tar.Header, contents *sparsePortTree) error {
	name := header.Name
	before, err := entry.Info()
	if err != nil {
		return err
	}
	file, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return fmt.Errorf("recipe file %q changed while opening", name)
	}
	logical := treeEntry{Kind: fileEntry, Executable: info.Mode().Perm()&0o111 != 0}
	if err := contents.add(name, logical, info.Size()); err != nil {
		return err
	}
	header.Typeflag, header.Mode, header.Size = tar.TypeReg, int64(fileMode(logical)), info.Size()
	if err := archive.WriteHeader(header); err != nil {
		return err
	}
	hash := sha256.New()
	n, err := io.Copy(archive, io.TeeReader(io.LimitReader(contextReader{ctx, file}, header.Size+1), hash))
	if err != nil {
		return err
	}
	if n != header.Size {
		return fmt.Errorf("recipe file %q changed size while packing", name)
	}
	logical.SHA256 = fmt.Sprintf("%x", hash.Sum(nil))
	contents.entries[name] = logical
	return nil
}

// unpackSparsePort verifies both the bytes and the extracted tree in a private,
// empty stage. The caller publishes the stage only after this returns success.
func unpackSparsePort(ctx context.Context, r io.Reader, stage, expectedArchive, expectedTree string) error {
	if !validDigest(expectedArchive) || !validDigest(expectedTree) {
		return fmt.Errorf("invalid sparse recipe archive or tree SHA-256")
	}
	raw := &io.LimitedReader{R: contextReader{ctx, r}, N: maxSparsePortInput + 1}
	hash := sha256.New()
	compressed := bufio.NewReader(io.TeeReader(raw, hash))
	frame, err := openSparsePortFrame(compressed)
	if err != nil {
		return err
	}
	decoder, err := zstd.NewReader(frame, zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxMemory(sparsePortWindow), zstd.WithDecoderMaxWindow(sparsePortWindow),
		zstd.WithDecodeBuffersBelow(0))
	if err != nil {
		return err
	}
	defer decoder.Close()
	root, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer root.Close()
	contents := newSparsePortTree()
	err = readSparsePortTar(ctx, root, decoder, contents)
	if raw.N == 0 {
		return fmt.Errorf("sparse recipe archive exceeds %d compressed bytes", maxSparsePortInput)
	}
	if err != nil {
		return err
	}
	if actual := fmt.Sprintf("%x", hash.Sum(nil)); actual != expectedArchive {
		return fmt.Errorf("recipe archive SHA-256 mismatch: expected %s, got %s", expectedArchive, actual)
	}
	if err := contents.verify(expectedTree); err != nil {
		return err
	}
	return ctx.Err()
}

func readSparsePortTar(ctx context.Context, root *os.Root, stream io.Reader, contents *sparsePortTree) error {
	decoded := &tarStream{source: contextReader{ctx, stream}, limit: maxSparsePortDecoded}
	archive := tar.NewReader(decoded)
	var padding int64
	for {
		start := decoded.read
		header, err := archive.Next()
		if err == io.EOF {
			if decoded.read-start != padding+1024 || decoded.tailZeros < 1024 {
				return fmt.Errorf("sparse recipe tar is missing its end marker: %w", io.ErrUnexpectedEOF)
			}
			return decoded.checkPadding()
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeDir && header.Typeflag != tar.TypeReg {
			return fmt.Errorf("unsupported sparse recipe tar entry %q (type %q)", header.Name, header.Typeflag)
		}
		if err := checkSparsePortHeader(header); err != nil {
			return err
		}
		name := header.Name
		if header.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
			if err := contents.add(name, treeEntry{Kind: directoryEntry}, 0); err != nil {
				return err
			}
			if err := root.Mkdir(filepath.FromSlash(name), 0o755); err != nil {
				return err
			}
		} else if err := unpackSparsePortFile(root, archive, header, contents); err != nil {
			return err
		}
		padding = -header.Size & 511
	}
}

func checkSparsePortHeader(header *tar.Header) error {
	if header.Format != tar.FormatUSTAR && header.Format != tar.FormatPAX ||
		header.Linkname != "" || header.Mode < 0 || header.Mode > 0o777 ||
		header.Typeflag == tar.TypeDir && header.Size != 0 {
		return fmt.Errorf("invalid sparse recipe tar header for %q", header.Name)
	}
	for key, value := range header.PAXRecords {
		if key != "path" || value != header.Name {
			return fmt.Errorf("unsupported sparse recipe tar metadata %q for %q", key, header.Name)
		}
	}
	return nil
}

func unpackSparsePortFile(root *os.Root, archive io.Reader, header *tar.Header, contents *sparsePortTree) error {
	name := header.Name
	entry := treeEntry{Kind: fileEntry, Executable: header.Mode&0o111 != 0}
	if err := contents.add(name, entry, header.Size); err != nil {
		return err
	}
	if entry.Executable && runtime.GOOS == "windows" {
		return fmt.Errorf("cannot materialize executable recipe file %q on Windows", name)
	}
	file, err := root.OpenFile(filepath.FromSlash(name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode(entry))
	if err != nil {
		return err
	}
	if entry.Executable {
		if err := file.Chmod(fileMode(entry)); err != nil {
			return errors.Join(err, file.Close())
		}
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), archive)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if n != header.Size {
		return fmt.Errorf("incomplete recipe file %q: %w", name, io.ErrUnexpectedEOF)
	}
	entry.SHA256 = fmt.Sprintf("%x", hash.Sum(nil))
	contents.entries[name] = entry
	return nil
}

type sparsePortTree struct {
	entries tree
	names   map[string]string
	bytes   int64
	overlay overlayBudget
}

func newSparsePortTree() *sparsePortTree {
	return &sparsePortTree{entries: make(tree), names: make(map[string]string)}
}

func (t *sparsePortTree) add(name string, entry treeEntry, size int64) error {
	if len(name) > 1024 || strings.Count(name, "/") >= 64 {
		return fmt.Errorf("unsafe sparse recipe path %q", name)
	}
	if err := checkPath(t.names, name); err != nil {
		return err
	}
	if _, exists := t.entries[name]; exists {
		return fmt.Errorf("duplicate sparse recipe entry %q", name)
	}
	if parent := path.Dir(name); parent != "." && t.entries[parent].Kind != directoryEntry {
		return fmt.Errorf("sparse recipe entry %q requires a preceding directory %q", name, parent)
	}
	if len(t.entries) >= maxSparsePortEntries {
		return fmt.Errorf("sparse recipe exceeds %d entries", maxSparsePortEntries)
	}
	if size < 0 || size > maxSparsePortFile || name == "port.toml" && size > maxSparsePortManifest {
		return fmt.Errorf("sparse recipe file %q exceeds its size limit", name)
	}
	if size > maxSparsePortOutput-t.bytes {
		return fmt.Errorf("sparse recipe exceeds %d expanded file bytes", maxSparsePortOutput)
	}
	overlayFile, err := t.overlay.record(name, entry.Kind == directoryEntry)
	if err != nil {
		return err
	}
	if overlayFile {
		if _, err := t.overlay.limit(name, nil, size); err != nil {
			return err
		}
	}
	t.bytes += size
	t.entries[name] = entry
	return nil
}

func (t *sparsePortTree) verify(expected string) error {
	if t.entries["port.toml"].Kind != fileEntry {
		return fmt.Errorf("sparse recipe has no regular port.toml")
	}
	if actual := treeDigest(t.entries); actual != expected {
		return fmt.Errorf("recipe tree SHA-256 mismatch: expected %s, got %s", expected, actual)
	}
	return nil
}

// sparsePortFrame tracks Zstandard block boundaries while passing the original
// bytes to the decoder. This excludes additional or skippable trailing frames.
type sparsePortFrame struct {
	source    *bufio.Reader
	remaining int
	checksum  bool
	last      bool
}

func openSparsePortFrame(r *bufio.Reader) (*sparsePortFrame, error) {
	data, err := r.Peek(zstd.HeaderMaxSize)
	if err != nil && err != io.EOF {
		return nil, err
	}
	var header zstd.Header
	if err := header.Decode(data); err != nil {
		return nil, fmt.Errorf("invalid sparse recipe Zstandard frame: %w", err)
	}
	if header.Skippable || header.DictionaryID != 0 || header.WindowSize > sparsePortWindow ||
		header.SingleSegment && header.FrameContentSize > sparsePortWindow ||
		header.HasFCS && header.FrameContentSize > maxSparsePortDecoded {
		return nil, fmt.Errorf("unsupported sparse recipe Zstandard frame")
	}
	return &sparsePortFrame{source: r, remaining: header.HeaderSize, checksum: header.HasCheckSum}, nil
}

func (f *sparsePortFrame) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if f.remaining == 0 {
		if f.last {
			_, err := f.source.Peek(1)
			if err == nil {
				err = fmt.Errorf("unexpected data after sparse recipe Zstandard frame")
			}
			return 0, err
		}
		block, err := f.source.Peek(3)
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		field := uint32(block[0]) | uint32(block[1])<<8 | uint32(block[2])<<16
		size := int(field >> 3)
		if size > 128<<10 {
			return 0, fmt.Errorf("oversized sparse recipe Zstandard block")
		}
		switch (field >> 1) & 3 {
		case 1: // An RLE block stores one byte irrespective of its decoded size.
			size = 1
		case 3:
			return 0, fmt.Errorf("invalid sparse recipe Zstandard block type")
		}
		f.last = field&1 != 0
		f.remaining = 3 + size
		if f.last && f.checksum {
			f.remaining += 4
		}
	}
	n, err := f.source.Read(p[:min(len(p), f.remaining)])
	f.remaining -= n
	if err == io.EOF && f.remaining != 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}
