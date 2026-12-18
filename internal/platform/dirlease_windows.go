package platform

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// TryDirectoryLease 为已有目录创建命名互斥对象，无需写入锁文件。最后一个句柄关闭后，
// 系统自动回收对象。
func TryDirectoryLease(path string) (func() error, bool, error) {
	return tryDirectoryLease(path, false)
}

// tryDirectoryLease 根据目录句柄取得卷序列号和文件索引，
// 确保同一目录的不同路径共用一个互斥对象。默认拒绝末级重解析点。
func tryDirectoryLease(path string, followLinks bool) (func() error, bool, error) {
	name, err := windowsPath(path)
	if err != nil {
		return nil, false, err
	}
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if !followLinks {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	dir, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil, false, &os.PathError{Op: "open directory", Path: path, Err: err}
	}
	defer windows.CloseHandle(dir)
	var identity windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(dir, &identity); err != nil {
		return nil, false, &os.PathError{Op: "identify directory", Path: path, Err: err}
	}
	if identity.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || !followLinks && identity.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, false, fmt.Errorf("expected a local directory at %s", path)
	}
	mutexName, err := windows.UTF16PtrFromString(fmt.Sprintf(`Global\cpx-project-%08x-%08x%08x`,
		identity.VolumeSerialNumber, identity.FileIndexHigh, identity.FileIndexLow))
	if err != nil {
		return nil, false, err
	}
	// 只有首次创建该对象的进程能继续。用句柄存活期表示租约，
	// 避免依赖特定操作系统线程对互斥量的所有权。
	mutex, err := windows.CreateMutex(nil, false, mutexName)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, false, windows.CloseHandle(mutex)
	}
	if err != nil {
		return nil, false, &os.PathError{Op: "lock directory", Path: path, Err: err}
	}
	return func() error { return windows.CloseHandle(mutex) }, true, nil
}
