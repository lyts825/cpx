package toolchain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"
)

func verifyInstalled(ctx context.Context, directory string, metadata *index, full bool) error {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	if full {
		if dist := metadata.release; dist.archive != "" {
			if err := authenticate(ctx, dist.archive, dist.digest, "archive", maxBundleSize); err != nil {
				return err
			}
		}
		tree, err := readTree(ctx, metadata)
		if err != nil {
			return err
		}
		err = verifyTree(ctx, root, metadata, tree)
		if err != nil {
			return err
		}
	} else if err := verifyCritical(ctx, root, metadata); err != nil {
		return err
	}
	now := time.Now()
	_ = root.Chtimes(readyName, now, now)
	return nil
}

type part struct {
	file        *os.File
	start, size int64
	digest      [sha256.Size]byte
}

func (piece part) verify(buffer []byte, digest hash.Hash) error {
	var sum [sha256.Size]byte
	if piece.size <= int64(len(buffer)) {
		data := buffer[:piece.size]
		if _, err := piece.file.ReadAt(data, piece.start); err != nil {
			return err
		}
		sum = sha256.Sum256(data)
	} else {
		section := io.NewSectionReader(piece.file, piece.start, piece.size)
		digest.Reset()
		if n, err := io.CopyBuffer(digest, section, buffer); err != nil {
			return err
		} else if n != piece.size {
			return io.ErrUnexpectedEOF
		}
		digest.Sum(sum[:0])
	}
	if sum != piece.digest {
		return fmt.Errorf("SHA-256 mismatch for %s at offset %d", piece.file.Name(), piece.start)
	}
	return nil
}

func verifyCritical(ctx context.Context, root *os.Root, metadata *index) error {
	executables := map[string]bool{
		metadata.CC.Path: true, metadata.CXX.Path: true, metadata.AR.Path: true,
	}
	groups := make(map[string]os.FileInfo)
	dirs := make(map[string]bool)
	var parts []part
	var maxPart int64
	for _, name := range slices.Sorted(maps.Keys(metadata.CriticalFiles)) {
		expected := metadata.CriticalFiles[name]
		native := filepath.FromSlash(name)
		resolved := filepath.FromSlash(expected.target(name))
		if err := verifyParents(root, dirs, resolved); err != nil {
			return err
		}
		info := groups[resolved]
		if info == nil {
			var err error
			info, err = root.Lstat(resolved)
			if err != nil || !info.Mode().IsRegular() || info.Size() != expected.Size {
				return fmt.Errorf("required toolchain file %s has the wrong type or size", name)
			}
			file, err := openRegular(root, resolved, info)
			if err != nil {
				return err
			}
			defer file.Close()
			groups[resolved] = info
			for i, digest := range expected.Chunks {
				start := int64(i) * chunkSize
				size := min(chunkSize, expected.Size-start)
				piece := part{file: file, start: start, size: size}
				_, _ = hex.Decode(piece.digest[:], []byte(digest))
				parts = append(parts, piece)
				maxPart = max(maxPart, size)
			}
		}
		if native != resolved {
			alias, err := root.Stat(native)
			if err != nil || !os.SameFile(alias, info) {
				return fmt.Errorf("critical toolchain alias %s no longer refers to %s", name, expected.target(name))
			}
		}
		if executables[name] && runtime.GOOS != "windows" && info.Mode().Perm()&0o100 == 0 {
			return fmt.Errorf("required executable %s is unavailable", name)
		}
	}
	for _, name := range metadata.Licenses {
		info, err := root.Stat(filepath.FromSlash(name))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("required license %s is unavailable", name)
		}
	}
	for _, name := range metadata.RuntimeDirs {
		info, err := root.Stat(filepath.FromSlash(name))
		if err != nil || !info.IsDir() {
			return fmt.Errorf("required runtime directory %s is unavailable", name)
		}
	}
	failures := make([]error, len(parts))
	workers := min(4, runtime.GOMAXPROCS(0), len(parts))
	readSize := maxPart
	if runtime.GOOS != "windows" {
		// POSIX pread does not have Windows' seek and descriptor locking
		// cost. Smaller reads let the hash consume each block from CPU cache.
		readSize = min(readSize, 128<<10)
	}
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			buffer := make([]byte, readSize)
			var digest hash.Hash
			if runtime.GOOS != "windows" {
				digest = sha256.New()
			}
			for i := worker; i < len(parts) && ctx.Err() == nil; i += workers {
				failures[i] = parts[i].verify(buffer, digest)
			}
		})
	}
	group.Wait()
	for _, err := range failures {
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func verifyParents(root *os.Root, dirs map[string]bool, name string) error {
	for dir := filepath.Dir(name); dir != "." && !dirs[dir]; dir = filepath.Dir(dir) {
		info, err := root.Lstat(dir)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("required toolchain directory %s is unavailable", dir)
		}
		dirs[dir] = true
	}
	return nil
}

func openRegular(root *os.Root, name string, info fs.FileInfo) (*os.File, error) {
	file, err := openToolchainFile(root, name)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) ||
		opened.Size() != info.Size() || opened.Mode() != info.Mode() {
		file.Close()
		return nil, fmt.Errorf("toolchain file changed while opening %s", name)
	}
	return file, nil
}

type verification struct {
	entry member
	info  fs.FileInfo
}

func verifyTree(ctx context.Context, root *os.Root, metadata *index, tree *treeIndex) error {
	critical := make(map[string]criticalFile, len(metadata.CriticalFiles))
	for name, file := range metadata.CriticalFiles {
		critical[file.target(name)] = file
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	const maxWorkers = 8
	tasks := make(chan verification, 2*maxWorkers)
	var group sync.WaitGroup
	for range min(maxWorkers, runtime.GOMAXPROCS(0)) {
		group.Go(func() {
			buffer := make([]byte, 128<<10)
			for work := range tasks {
				if ctx.Err() != nil {
					return
				}
				file, err := openRegular(root, filepath.FromSlash(work.entry.Path), work.info)
				if err != nil {
					cancel(err)
					return
				}
				links, err := fileLinkCount(file)
				if err == nil && links != 1+tree.links[work.entry.Path] {
					err = fmt.Errorf("hard link count mismatch: have %d, expected %d", links, 1+tree.links[work.entry.Path])
				}
				if err == nil {
					stream := &boundedStream{ctx: ctx, source: file, limit: work.entry.Size + 1}
					err = copyVerified(stream, nil, work.entry, critical[work.entry.Path], buffer)
				}
				_ = file.Close()
				if err != nil {
					cancel(fmt.Errorf("verify %q: %w", work.entry.Path, err))
					return
				}
			}
		})
	}
	count, markers := 0, 0
	walkErr := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		switch name {
		case ".":
			return nil
		case readyName, leaseName:
			ok, err := hasMarker(root, name, metadata.release.digest+"\n")
			if err != nil || !ok {
				return fmt.Errorf("invalid toolchain marker %s", name)
			}
			markers++
			return nil
		}
		expected, ok := tree.find(name)
		if !ok {
			return fmt.Errorf("unexpected installed file %s", name)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if err := verifyMember(root, expected, info); err != nil {
			return err
		}
		count++
		if expected.Type == treeFile {
			select {
			case tasks <- verification{entry: expected, info: info}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	if walkErr != nil {
		cancel(walkErr)
	}
	close(tasks)
	group.Wait()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if count != len(tree.entries) {
		return fmt.Errorf("toolchain member count mismatch: have %d, expected %d", count, len(tree.entries))
	}
	if markers != 2 {
		return fmt.Errorf("toolchain publication markers are incomplete")
	}
	return nil
}

func verifyMember(root *os.Root, entry member, info fs.FileInfo) error {
	native := filepath.FromSlash(entry.Path)
	mode := info.Mode()
	var kind fs.FileMode
	switch entry.Type {
	case treeDir:
		kind = fs.ModeDir
	case treeSymlink:
		kind = fs.ModeSymlink
	}
	if mode.Type() != kind {
		return fmt.Errorf("type mismatch for %s", entry.Path)
	}
	permissions := fs.FileMode(entry.Mode)
	if runtime.GOOS == "windows" {
		// Windows exposes the DOS read-only attribute as the owner write bit.
		if permissions&0o200 != mode.Perm()&0o200 {
			return fmt.Errorf("mode mismatch for %s", entry.Path)
		}
	} else if mode.Perm() != permissions || mode&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		return fmt.Errorf("mode mismatch for %s", entry.Path)
	}
	switch entry.Type {
	case treeFile:
		if info.Size() != entry.Size {
			return fmt.Errorf("size mismatch for %s", entry.Path)
		}
	case treeSymlink:
		target, err := root.Readlink(native)
		if err != nil || target != filepath.FromSlash(entry.Link) {
			return fmt.Errorf("symlink target mismatch for %s", entry.Path)
		}
	case treeHardlink:
		target, err := root.Lstat(filepath.FromSlash(entry.Link))
		if err != nil || !os.SameFile(info, target) {
			return fmt.Errorf("hard link %s no longer refers to %s", entry.Path, entry.Link)
		}
	}
	return nil
}

func hasMarker(root *os.Root, name, expected string) (bool, error) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(expected)) {
		return false, err
	}
	file, err := openRegular(root, name, info)
	if err != nil {
		return false, err
	}
	defer file.Close()
	got, err := io.ReadAll(io.LimitReader(file, int64(len(expected))+1))
	return string(got) == expected, err
}
