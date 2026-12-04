package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const cacheEntryShare = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

func removeCacheTree(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	removal := windowsCacheRemoval{root: path}
	return removal.remove(0, path, path, isCacheLink(info.Mode()))
}

type windowsCacheRemoval struct {
	root  string
	links map[windowsCacheFileID]uint32
}

type windowsCacheFileID struct{ volume, high, low uint32 }

func cacheFileID(info windows.ByHandleFileInformation) windowsCacheFileID {
	return windowsCacheFileID{info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow}
}

func openWindowsCacheEntry(parent windows.Handle, name string, access uint32) (windows.Handle, error) {
	return openWindowsEntry(parent, name, access, cacheEntryShare)
}

func openWindowsEntry(parent windows.Handle, name string, access, share uint32) (windows.Handle, error) {
	if parent == 0 {
		path, err := sourceObjectPath(name)
		if err != nil {
			return 0, err
		}
		wide, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return 0, err
		}
		return windows.CreateFile(wide, access, share, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `:\/`) {
		return 0, fmt.Errorf("invalid cache child name %q", name)
	}
	wide, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	var attributes windows.OBJECT_ATTRIBUTES
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	attributes.RootDirectory = parent
	attributes.ObjectName = wide
	attributes.Attributes = windows.OBJ_CASE_INSENSITIVE
	options := uint32(windows.FILE_OPEN_REPARSE_POINT)
	if access != windows.DELETE {
		access |= windows.SYNCHRONIZE
		options |= windows.FILE_SYNCHRONOUS_IO_NONALERT
	}
	var handle windows.Handle
	err = windows.NtCreateFile(&handle, access, &attributes,
		&windows.IO_STATUS_BLOCK{}, nil, 0, share, windows.FILE_OPEN,
		options, 0, 0)
	return handle, windowsCacheError(err)
}

func openSameWindowsCacheEntry(parent windows.Handle, name string, access uint32, info windows.ByHandleFileInformation) (windows.Handle, error) {
	handle, err := openWindowsCacheEntry(parent, name, access|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return 0, err
	}
	var actual windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &actual)
	if err == nil && !sameWindowsFile(actual, info) {
		err = fmt.Errorf("cache entry changed: %q", name)
	}
	if err != nil {
		windows.CloseHandle(handle)
		return 0, err
	}
	return handle, nil
}

func sameWindowsFile(a, b windows.ByHandleFileInformation) bool {
	const kind = windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_REPARSE_POINT
	return a.FileAttributes&kind == b.FileAttributes&kind && a.VolumeSerialNumber == b.VolumeSerialNumber &&
		a.FileIndexHigh == b.FileIndexHigh && a.FileIndexLow == b.FileIndexLow
}

func realWindowsDirectory(attributes uint32) bool {
	return attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 && attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

func isCacheLink(mode fs.FileMode) bool {
	return mode&(fs.ModeSymlink|fs.ModeIrregular) != 0
}

func windowsCacheError(err error) error {
	if status, ok := err.(windows.NTStatus); ok {
		return status.Errno()
	}
	return err
}

func grantWindowsCacheDirectoryRemoval(handle windows.Handle) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if !realWindowsDirectory(info.FileAttributes) {
		return windows.ERROR_ACCESS_DENIED
	}
	acl, err := sourceACLs()
	if err != nil {
		return err
	}
	// This operation updates only the open directory's security descriptor.
	// It does not propagate an ACL to children, which can include hard links.
	return windows.SetKernelObjectSecurity(handle, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, acl.removable)
}

func (r *windowsCacheRemoval) remove(parent windows.Handle, name, path string, link bool) error {
	if link {
		// Do not inspect or open the reparse target. The parent can give us
		// DELETE on the link itself even when its attributes cannot be read.
		handle, err := openWindowsCacheEntry(parent, name, windows.DELETE)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return &os.PathError{Op: "open cache link for deletion", Path: path, Err: err}
		}
		defer windows.CloseHandle(handle)
		deleteEntry := byte(1)
		if err := windowsCacheError(windows.NtSetInformationFile(handle, &windows.IO_STATUS_BLOCK{}, &deleteEntry, 1, windows.FileDispositionInformation)); err != nil {
			return &os.PathError{Op: "unlink cache link", Path: path, Err: err}
		}
		return nil
	}
	const unlink = windows.DELETE | windows.FILE_READ_ATTRIBUTES
	handle, err := openWindowsCacheEntry(parent, name, unlink)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		editable, openErr := openWindowsCacheEntry(parent, name, windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
		if openErr == nil {
			fixErr := grantWindowsCacheDirectoryRemoval(editable)
			windows.CloseHandle(editable)
			if fixErr == nil {
				handle, err = openWindowsCacheEntry(parent, name, unlink)
			} else if !errors.Is(fixErr, windows.ERROR_ACCESS_DENIED) {
				err = fixErr
			}
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &os.PathError{Op: "open cache entry for deletion", Path: path, Err: err}
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return &os.PathError{Op: "inspect cache entry", Path: path, Err: err}
	}
	if realWindowsDirectory(info.FileAttributes) {
		if err := r.removeChildren(parent, name, path, info); err != nil {
			return err
		}
	}
	err = unlinkWindowsCacheEntry(handle, info.FileAttributes)
	if err != nil && info.FileAttributes&windows.FILE_ATTRIBUTE_READONLY != 0 && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		err = r.removeReadonly(parent, name, info)
	}
	if err != nil {
		return &os.PathError{Op: "unlink cache entry", Path: path, Err: err}
	}
	if count := r.links[cacheFileID(info)]; count > 0 {
		r.links[cacheFileID(info)] = count - 1
	}
	return nil
}

func (r *windowsCacheRemoval) removeChildren(parent windows.Handle, name, path string, info windows.ByHandleFileInformation) error {
	listing, err := openSameWindowsCacheEntry(parent, name, windows.FILE_LIST_DIRECTORY, info)
	if err != nil {
		return &os.PathError{Op: "open cache directory", Path: path, Err: err}
	}
	dir := os.NewFile(uintptr(listing), path)
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	adjusted := false
	for _, entry := range entries {
		childName := entry.Name()
		child := filepath.Join(path, childName)
		link := isCacheLink(entry.Type())
		err := r.remove(listing, childName, child, link)
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && !adjusted {
			editable, openErr := openSameWindowsCacheEntry(parent, name, windows.WRITE_DAC, info)
			if openErr != nil {
				return errors.Join(err, openErr)
			}
			fixErr := grantWindowsCacheDirectoryRemoval(editable)
			windows.CloseHandle(editable)
			if fixErr != nil {
				return errors.Join(err, fixErr)
			}
			adjusted = true
			err = r.remove(listing, childName, child, link)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *windowsCacheRemoval) removeReadonly(parent windows.Handle, name string, info windows.ByHandleFileInformation) error {
	const unlinkWithAttrs = windows.DELETE | windows.FILE_WRITE_ATTRIBUTES
	writable, err := openSameWindowsCacheEntry(parent, name, unlinkWithAttrs, info)
	if err == nil {
		if unlinkErr := unlinkWindowsCacheEntry(writable, info.FileAttributes); unlinkErr == nil {
			return windows.CloseHandle(writable)
		}
		windows.CloseHandle(writable)
	}
	// Older NTFS combinations can require WRITE_ATTRIBUTES even for an
	// ignore-read-only unlink. Never acquire new permissions or clear the
	// attribute on an inode whose links are not all in the isolated tree.
	if !realWindowsDirectory(info.FileAttributes) && info.NumberOfLinks > 1 {
		if r.links == nil {
			r.links = make(map[windowsCacheFileID]uint32)
			if err := r.inventoryLinks(0, r.root); err != nil {
				return err
			}
		}
		if r.links[cacheFileID(info)] != info.NumberOfLinks {
			return fmt.Errorf("read-only cache file has hard links outside the isolated subtree")
		}
	}
	if err != nil {
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		editable, err := openSameWindowsCacheEntry(parent, name, windows.WRITE_DAC, info)
		if err != nil {
			return err
		}
		fixErr := grantWindowsReadonlyRemoval(editable, info)
		windows.CloseHandle(editable)
		if fixErr != nil {
			return fixErr
		}
	}
	writable, err = openSameWindowsCacheEntry(parent, name, unlinkWithAttrs, info)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(writable)
	var current windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(writable, &current); err != nil {
		return err
	}
	if current.NumberOfLinks != info.NumberOfLinks {
		return fmt.Errorf("cache file links changed during removal")
	}
	if err := unlinkWindowsCacheEntry(writable, current.FileAttributes); err == nil {
		return nil
	}
	// Fall back on Windows versions lacking the ignore-read-only disposition.
	// Zero timestamps retain the corresponding values. The opened entry was
	// checked above and all of its links belong to this removal.
	var basic struct {
		creation, accessed, written, changed int64
		attributes, padding                  uint32
	}
	basic.attributes = current.FileAttributes &^ windows.FILE_ATTRIBUTE_READONLY
	if basic.attributes == 0 {
		basic.attributes = windows.FILE_ATTRIBUTE_NORMAL
	}
	if err := windows.SetFileInformationByHandle(writable, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return err
	}
	return unlinkWindowsCacheEntry(writable, basic.attributes)
}

func grantWindowsReadonlyRemoval(handle windows.Handle, info windows.ByHandleFileInformation) error {
	if realWindowsDirectory(info.FileAttributes) {
		return grantWindowsCacheDirectoryRemoval(handle)
	}
	var actual windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &actual); err != nil {
		return err
	}
	if !sameWindowsFile(info, actual) || actual.NumberOfLinks != info.NumberOfLinks || actual.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("cache file changed during removal")
	}
	acl, err := sourceACLs()
	if err != nil {
		return err
	}
	return windows.SetKernelObjectSecurity(handle, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, acl.sealed)
}

func (r *windowsCacheRemoval) inventoryLinks(parent windows.Handle, name string) error {
	handle, err := openWindowsCacheEntry(parent, name, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &info)
	windows.CloseHandle(handle)
	if err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return err
	}
	if !realWindowsDirectory(info.FileAttributes) {
		if info.NumberOfLinks > 1 {
			r.links[cacheFileID(info)]++
		}
		return nil
	}
	listing, err := openSameWindowsCacheEntry(parent, name, windows.FILE_LIST_DIRECTORY, info)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(listing), name)
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := r.inventoryLinks(listing, entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

func unlinkWindowsCacheEntry(handle windows.Handle, attributes uint32) error {
	flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
	err := windows.NtSetInformationFile(handle, &windows.IO_STATUS_BLOCK{}, (*byte)(unsafe.Pointer(&flags)),
		uint32(unsafe.Sizeof(flags)), windows.FileDispositionInformationEx)
	switch err {
	case windows.STATUS_INVALID_INFO_CLASS, windows.STATUS_INVALID_PARAMETER, windows.STATUS_NOT_SUPPORTED:
		if attributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
			return fmt.Errorf("filesystem cannot unlink a read-only cache entry without changing its attributes: %w", windowsCacheError(err))
		}
		deleteEntry := byte(1)
		err = windows.NtSetInformationFile(handle, &windows.IO_STATUS_BLOCK{}, &deleteEntry, 1, windows.FileDispositionInformation)
	}
	return windowsCacheError(err)
}
