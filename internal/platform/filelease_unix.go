//go:build darwin || linux || dragonfly || freebsd || illumos || netbsd || openbsd

package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func tryLockFile(path string, mode LeaseMode, flags int) (func() error, bool, error) {
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, false, err
	}
	acquired, err := tryFlock(int(file.Fd()), mode)
	if acquired {
		return file.Close, true, nil
	}
	// NFS may require write access for an exclusive flock. Preserve read-only
	// opens on local filesystems and retry when the lock file is writable.
	if mode == ExclusiveLease && flags&os.O_RDWR == 0 && (errors.Is(err, unix.EIO) || errors.Is(err, unix.EBADF)) {
		if info, statErr := file.Stat(); statErr == nil && info.Mode().Perm()&0o600 == 0o600 {
			if err := file.Close(); err != nil {
				return nil, false, err
			}
			return tryLockFile(path, mode, flags|os.O_RDWR)
		}
	}
	if err != nil {
		err = &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return nil, false, errors.Join(err, file.Close())
}

func tryFlock(fd int, mode LeaseMode) (bool, error) {
	flags := unix.LOCK_SH | unix.LOCK_NB
	if mode == ExclusiveLease {
		flags = unix.LOCK_EX | unix.LOCK_NB
	}
	for {
		err := unix.Flock(fd, flags)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EWOULDBLOCK) {
			return false, nil
		}
		return err == nil, err
	}
}
