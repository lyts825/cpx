//go:build darwin || linux || dragonfly || freebsd || netbsd || openbsd

package platform

import (
	"os"

	"golang.org/x/sys/unix"
)

// TryDirectoryLease coordinates use of an existing directory without writing
// a lock file. An interrupted process releases the lease through the kernel.
func TryDirectoryLease(path string) (func() error, bool, error) {
	return tryDirectoryLease(path, false)
}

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
