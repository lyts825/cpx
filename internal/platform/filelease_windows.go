package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// tryLockFile 将租约绑定到打开的文件句柄，释放时先解除字节区间锁再关闭文件，
// 并合并两步可能产生的错误。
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

// tryWindowsFileLock 以立即返回模式申请字节区间锁。
// 共享冲突、锁冲突和未立即完成的请求都按竞争处理。
func tryWindowsFileLock(handle windows.Handle, mode LeaseMode) (bool, error) {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if mode == ExclusiveLease {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	// 沿用早期 cpx 版本从偏移 0 开始的单字节锁区间，保证不同版本之间仍能互斥。
	err := windows.LockFileEx(handle, flags, 0, 1, 0, &windows.Overlapped{})
	if sharingConflict(err) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return false, nil
	}
	return err == nil, err
}
