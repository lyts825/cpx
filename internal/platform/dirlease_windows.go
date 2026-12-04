package platform

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// TryDirectoryLease coordinates use of an existing directory without writing
// a lock file. The mutex object exists only while a process holds a handle.
func TryDirectoryLease(path string) (func() error, bool, error) {
	return tryDirectoryLease(path, false)
}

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
	// Only the process that creates the named object may proceed. Holding
	// its handle avoids a dependency on ownership by a specific OS thread.
	mutex, err := windows.CreateMutex(nil, false, mutexName)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, false, windows.CloseHandle(mutex)
	}
	if err != nil {
		return nil, false, &os.PathError{Op: "lock directory", Path: path, Err: err}
	}
	return func() error { return windows.CloseHandle(mutex) }, true, nil
}
