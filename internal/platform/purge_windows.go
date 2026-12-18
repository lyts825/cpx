package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// plainPurgeEntry 排除重解析点和无法确认属性的条目，文件或目录类型由调用方另行核对。
func plainPurgeEntry(path string) bool {
	attrs, err := fileAttributes(path)
	return err == nil && attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

// tryPurgeFileLease 在同一 Windows 句柄上核实文件类型并申请独占锁。预演只打开已有文件，
// 正式清理还要请求删除权限。
func tryPurgeFileLease(path string, dryRun bool) (*purgeFileLease, bool, error) {
	name, err := windowsPath(path)
	if err != nil {
		return nil, false, err
	}
	access, disposition := uint32(windows.GENERIC_READ), uint32(windows.OPEN_EXISTING)
	if !dryRun {
		access |= windows.DELETE
		disposition = windows.OPEN_ALWAYS
	}
	handle, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, disposition, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if dryRun && errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if sharingConflict(err) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, &os.PathError{Op: "open cache lock", Path: path, Err: err}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil || info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		_ = windows.CloseHandle(handle)
		if err == nil {
			err = windows.ERROR_INVALID_PARAMETER
		}
		return nil, false, &os.PathError{Op: "verify cache lock", Path: path, Err: err}
	}
	acquired, err := tryWindowsFileLock(handle, ExclusiveLease)
	if !acquired {
		_ = windows.CloseHandle(handle)
		if err == nil {
			return nil, true, nil
		}
		return nil, false, &os.PathError{Op: "lock cache", Path: path, Err: err}
	}
	// 通过原句柄标记删除，避免在释放锁后按路径重新定位到其他进程刚创建的同名文件。
	return &purgeFileLease{close: func() error { return windows.CloseHandle(handle) }, remove: func() error {
		deleteFile := byte(1)
		if err := windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, &deleteFile, 1); err != nil {
			return &os.PathError{Op: "remove cache lock", Path: path, Err: err}
		}
		return nil
	}}, false, nil
}
