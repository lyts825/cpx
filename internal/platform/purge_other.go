//go:build !windows

package platform

import (
	"errors"
	"os"

	"github.com/gofrs/flock"
)

func plainPurgeEntry(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && (info.Mode().IsRegular() || info.IsDir())
}

func tryPurgeFileLease(path string, dryRun bool) (*purgeFileLease, bool, error) {
	flags := os.O_RDONLY
	if !dryRun {
		flags |= os.O_CREATE
	}
	lock := flock.New(path, flock.SetFlag(flags))
	acquired, err := lock.TryLock()
	if dryRun && errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || !acquired {
		return nil, err == nil, err
	}
	return &purgeFileLease{close: lock.Close, remove: func() error { return Remove(path) }}, false, nil
}
