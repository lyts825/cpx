package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func tryLockFile(path string, mode LeaseMode, flags int) (func() error, bool, error) {
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, false, err
	}
	handle := windows.Handle(file.Fd())
	acquired, err := tryWindowsFileLock(handle, mode)
	if !acquired {
		if err != nil {
			err = &os.PathError{Op: "lock", Path: path, Err: err}
		}
		return nil, false, errors.Join(err, file.Close())
	}
	return func() error {
		err := windows.UnlockFileEx(handle, 0, 1, 0, &windows.Overlapped{})
		return errors.Join(err, file.Close())
	}, true, nil
}

func tryWindowsFileLock(handle windows.Handle, mode LeaseMode) (bool, error) {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if mode == ExclusiveLease {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	// Keep the byte range used by earlier cpx releases.
	err := windows.LockFileEx(handle, flags, 0, 1, 0, &windows.Overlapped{})
	if sharingConflict(err) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return false, nil
	}
	return err == nil, err
}
