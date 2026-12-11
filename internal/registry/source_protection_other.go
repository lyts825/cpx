//go:build !windows

package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

func setSourceProtection(path string, mode fs.FileMode, seal bool) error {
	want := protectedSourceMode(mode)
	if !seal {
		want |= 0o200
	}
	return os.Chmod(path, want)
}

func verifySourceProtection(path string, mode fs.FileMode) error {
	if mode.Perm() != protectedSourceMode(mode) || mode&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		return fmt.Errorf("source protection changed at %q", path)
	}
	return nil
}

func verifySourceEnvelope(string) error { return nil }

func (*sourcePins) openTree(string) ([]byte, *os.File, error) {
	return nil, nil, fmt.Errorf("source pins are only used on Windows")
}

func (*sourcePins) scanTree(*os.File) (tree, error) {
	return nil, fmt.Errorf("source pins are only used on Windows")
}

func removeCacheTree(path string) error {
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer parent.Close()
	return removeCacheEntry(parent, filepath.Base(path))
}

func removeCacheEntry(parent *os.Root, name string) error {
	info, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return parent.Remove(name)
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("cache directory changed: %q", dir.Name())
	}
	if mode := opened.Mode().Perm(); mode&0o700 != 0o700 {
		if err := dir.Chmod(".", mode|0o700); err != nil {
			return err
		}
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := removeCacheEntry(dir, entry.Name()); err != nil {
			return err
		}
	}
	return parent.Remove(name)
}
