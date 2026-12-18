//go:build !windows

package platform

import (
	"errors"
	"os"
)

// plainPurgeEntry 通过 Lstat 只接受常规文件和目录，不跟随末级链接。
func plainPurgeEntry(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && (info.Mode().IsRegular() || info.IsDir())
}

// tryPurgeFileLease 尝试独占旧版锁文件。预演时不创建缺失的文件，
// 实际清理后可以在仍持锁的情况下移除文件名。
func tryPurgeFileLease(path string, dryRun bool) (*purgeFileLease, bool, error) {
	flags := os.O_RDONLY
	if !dryRun {
		flags |= os.O_CREATE
	}
	release, acquired, err := tryFileLease(path, ExclusiveLease, flags)
	if dryRun && errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || !acquired {
		return nil, err == nil, err
	}
	return &purgeFileLease{close: release, remove: func() error { return Remove(path) }}, false, nil
}
