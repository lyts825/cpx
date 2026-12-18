//go:build linux || dragonfly || freebsd || netbsd || openbsd

package platform

import (
	"os"

	"golang.org/x/sys/unix"
)

// TryDirectoryLease 直接锁定已有目录，不创建额外锁文件。进程异常终止后，
// 内核会随描述符关闭而释放租约。
func TryDirectoryLease(path string) (func() error, bool, error) {
	return tryDirectoryLease(path, false)
}

// tryDirectoryLease 用不跨 exec 继承的目录描述符尝试独占锁。默认不跟随末级链接，
// 成功时由返回的函数关闭描述符。
func tryDirectoryLease(path string, followLinks bool) (func() error, bool, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
	if !followLinks {
		flags |= unix.O_NOFOLLOW
	}
	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		return nil, false, &os.PathError{Op: "open directory", Path: path, Err: err}
	}
	acquired, err := tryFlock(fd, ExclusiveLease)
	if !acquired {
		_ = unix.Close(fd)
		if err == nil {
			return nil, false, nil
		}
		return nil, false, &os.PathError{Op: "lock directory", Path: path, Err: err}
	}
	return func() error { return unix.Close(fd) }, true, nil
}
