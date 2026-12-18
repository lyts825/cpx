//go:build !windows && !linux && !dragonfly && !freebsd && !illumos && !netbsd && !openbsd

package platform

import (
	"errors"
	"os"
)

// tryLockFile 返回带锁文件路径的不支持错误，避免在缺少跨进程锁的宿主上无保护地继续操作。
func tryLockFile(path string, _ LeaseMode, _ int) (func() error, bool, error) {
	return nil, false, &os.PathError{Op: "lock", Path: path, Err: errors.ErrUnsupported}
}
