package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

type sourcePins struct {
	files []*os.File
}

func (p *sourcePins) close() error {
	if p == nil {
		return nil
	}
	var err error
	for _, file := range slices.Backward(p.files) {
		err = errors.Join(err, file.Close())
	}
	p.files = nil
	return err
}

func protectedSourceMode(mode fs.FileMode) fs.FileMode {
	if mode.IsDir() || mode.Perm()&0o111 != 0 {
		return 0o555
	}
	return 0o444
}

func sealSource(root string) error {
	type entry struct {
		path string
		mode fs.FileMode
	}
	var entries []entry
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		stat, err := d.Info()
		if err != nil {
			return err
		}
		if !stat.IsDir() && !stat.Mode().IsRegular() {
			return fmt.Errorf("unsupported source entry %q", path)
		}
		entries = append(entries, entry{path: path, mode: stat.Mode()})
		return nil
	}); err != nil {
		return err
	}
	// Close off each directory after its children have been sealed.
	for _, entry := range slices.Backward(entries) {
		if err := setSourceProtection(entry.path, entry.mode, true); err != nil {
			return fmt.Errorf("seal source entry %q: %w", entry.path, err)
		}
	}
	return nil
}

func removeSourceObject(dir string) error {
	if err := requireSourceDirectory(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return RemoveCacheTree(dir)
}

// RemoveCacheTree removes an already-isolated cache subtree. Callers must
// validate or detach the path before invoking it. Links are removed in place;
// only real directories can have their permissions loosened for removal.
func RemoveCacheTree(path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if path == filepath.Dir(path) {
		return fmt.Errorf("cannot remove filesystem root %q", path)
	}
	if err := removeCacheTree(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func requireSourceDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid source cache directory %q", path)
	}
	return nil
}
