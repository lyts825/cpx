package platform

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

const fileAddSubdirectory = windows.FILE_APPEND_DATA // Same access bit for directories.

func renameFile(from, to string) error {
	return moveFile(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func publishNewFile(from, to string) error {
	return moveFile(from, to, windows.MOVEFILE_WRITE_THROUGH)
}

func publishDirectoryStage(from, to string) error {
	return retryDirectoryPublication(from, to, publishNewFile)
}

func retryDirectoryPublication(from, to string, move func(string, string) error) error {
	err := retryFileOperation(func() error { return move(from, to) })
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return err
	}
	// A transient sharing handle can close before the sharing probes see it.
	// Allow one immediate retry of this final, non-replacing publication when
	// the destination is absent and handles confirm access on the same volume.
	if _, statErr := fileAttributes(to); !errors.Is(statErr, windows.ERROR_FILE_NOT_FOUND) {
		return err
	}
	volume, ok := directoryVolumeWithAccess(from, windows.DELETE)
	if !ok {
		return err
	}
	destinationVolume, ok := directoryVolumeWithAccess(filepath.Dir(to), fileAddSubdirectory)
	if !ok || volume != destinationVolume {
		return err
	}
	return move(from, to)
}

func moveFile(from, to string, flags uint32) error {
	source, err := windowsPath(from)
	if err == nil {
		var dest *uint16
		dest, err = windowsPath(to)
		if err == nil {
			err = windows.MoveFileEx(source, dest, flags)
		}
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// Win32 does not provide a directory fsync. Renames request write-through.
func syncDirectory(string) error {
	return nil
}

func retryableFileError(err error) bool {
	if sharingConflict(err) {
		return true
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return false
	}
	// Access denial alone also describes permanent ACL and attribute errors.
	// Probe delete sharing on the exact paths involved without changing them.
	var link *os.LinkError
	if errors.As(err, &link) {
		return renameSharingConflict(link.Old, link.New)
	}
	var path *os.PathError
	return errors.As(err, &path) && sharingConflict(probeFileAccess(path.Path, windows.DELETE))
}

func sharingConflict(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

func renameSharingConflict(from, to string) bool {
	fromErr := probeFileAccess(from, windows.DELETE)
	toErr := probeFileAccess(to, windows.DELETE)
	if sharingConflict(fromErr) || sharingConflict(toErr) {
		return true
	}
	if fromErr != nil || !errors.Is(toErr, os.ErrNotExist) {
		return false
	}
	attrs, err := fileAttributes(from)
	if err != nil || attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	// FILE_APPEND_DATA on a directory is FILE_ADD_SUBDIRECTORY. A real ACL
	// denial at the destination takes precedence over a busy source child.
	if err := probeFileAccess(filepath.Dir(to), fileAddSubdirectory); err != nil {
		return false
	}
	return directorySharingConflict(from)
}

func directorySharingConflict(root string) bool {
	// Windows can report access denied for a directory move when only a
	// descendant forbids delete sharing. Look for positive evidence in a
	// bounded set of local entries and skip reparse points.
	remaining := 128
	dirs := []string{root}
	for len(dirs) != 0 && remaining > 0 {
		dir := dirs[0]
		dirs = dirs[1:]
		attrs, err := fileAttributes(dir)
		if err != nil || attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			continue
		}
		entries, err := os.Open(dir)
		if err != nil {
			continue
		}
		items, _ := entries.ReadDir(remaining)
		_ = entries.Close()
		remaining -= len(items)
		for _, item := range items {
			path := filepath.Join(dir, item.Name())
			attrs, err := fileAttributes(path)
			if err != nil || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
				continue
			}
			if sharingConflict(probeFileAccess(path, windows.DELETE)) {
				return true
			}
			if attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
				dirs = append(dirs, path)
			}
		}
	}
	return false
}

func fileAttributes(path string) (uint32, error) {
	name, err := windowsPath(path)
	if err != nil {
		return 0, err
	}
	return windows.GetFileAttributes(name)
}

func probeFileAccess(path string, access uint32) error {
	handle, err := openFileForAccess(path, access)
	if err != nil {
		return err
	}
	return windows.CloseHandle(handle)
}

func directoryVolumeWithAccess(path string, access uint32) (uint32, bool) {
	handle, err := openFileForAccess(path, access|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return 0, false
	}
	const excluded = windows.FILE_ATTRIBUTE_READONLY | windows.FILE_ATTRIBUTE_REPARSE_POINT
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || info.FileAttributes&excluded != 0 {
		return 0, false
	}
	return info.VolumeSerialNumber, info.VolumeSerialNumber != 0
}

func openFileForAccess(path string, access uint32) (windows.Handle, error) {
	name, err := windowsPath(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

func windowsPath(path string) (*uint16, error) {
	if path == "" {
		return nil, windows.ERROR_PATH_NOT_FOUND
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if len(path) >= 248 && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if strings.HasPrefix(path, `\\`) {
			path = `\\?\UNC\` + path[2:]
		} else {
			path = `\\?\` + path
		}
	}
	return windows.UTF16PtrFromString(path)
}
