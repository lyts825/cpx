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

// cacheEntryShare 清理所用的短期句柄允许共享读、写和删除，
// 构建时用于保护源码的句柄则通过不同的共享模式单独打开。
const cacheEntryShare = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

// removeCacheTree 从已确认归属的根条目开始清理。先用 Lstat 判断是否为链接，
// 递归时不进入重解析目标。
func removeCacheTree(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	removal := windowsCacheRemoval{root: path}
	return removal.remove(0, path, path, isCacheLink(info.Mode()))
}

// windowsCacheRemoval 为一轮删除保存隔离根和按需建立的硬链接计数表。
// 每成功移除一个已登记名称，剩余计数就相应减少。
type windowsCacheRemoval struct {
	root  string
	links map[windowsCacheFileID]uint32
}

// windowsCacheFileID 用卷序列号和文件索引标识同一文件，
// 便于把目录树内的多个硬链接名称归到一起。
type windowsCacheFileID struct{ volume, high, low uint32 }

// cacheFileID 提取 Windows 文件身份的固定字段，文件属性和路径变化不参与此映射的键计算。
func cacheFileID(info windows.ByHandleFileInformation) windowsCacheFileID {
	return windowsCacheFileID{info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow}
}

// openWindowsCacheEntry 按清理流程的共享模式打开条目，
// 访问权限由检查、枚举或删除等具体操作分别指定。
func openWindowsCacheEntry(parent windows.Handle, name string, access uint32) (windows.Handle, error) {
	return openWindowsEntry(parent, name, access, cacheEntryShare)
}

// openWindowsEntry 顶层按扩展绝对路径打开，子项只接受单个名称并以已打开的父目录为根。
// 两条路径都要求打开重解析点本身。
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

// openSameWindowsCacheEntry 需要额外权限时重新打开条目，并比对原先记录的文件身份和类型，
// 避免把操作施加到同名替换对象。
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

// sameWindowsFile 同时核对卷、文件索引和目录及重解析点标志。
// 允许清理过程中只读等其他属性发生预期变化。
func sameWindowsFile(a, b windows.ByHandleFileInformation) bool {
	const kind = windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_REPARSE_POINT
	return a.FileAttributes&kind == b.FileAttributes&kind && a.VolumeSerialNumber == b.VolumeSerialNumber &&
		a.FileIndexHigh == b.FileIndexHigh && a.FileIndexLow == b.FileIndexLow
}

// realWindowsDirectory 只允许进入带目录属性且没有重解析标志的条目。
func realWindowsDirectory(attributes uint32) bool {
	return attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 && attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

// isCacheLink 识别 Go 标记为符号链接或非常规的条目，清理时只删除其名称。
func isCacheLink(mode fs.FileMode) bool {
	return mode&(fs.ModeSymlink|fs.ModeIrregular) != 0
}

// windowsCacheError 将底层 NT 状态转换成上层可通过 errors.Is 识别的 Windows 系统错误。
func windowsCacheError(err error) error {
	if status, ok := err.(windows.NTStatus); ok {
		return status.Errno()
	}
	return err
}

// grantWindowsCacheDirectoryRemoval 只为已核实的真实目录赋予移除子项所需的权限，
// 拒绝对链接或普通文件调用此操作。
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
	// 只更新当前打开目录的安全描述符，不把 ACL 传播到子项，以免影响可能拥有其他硬链接的文件。
	return windows.SetKernelObjectSecurity(handle, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, acl.removable)
}

// remove 根据条目类型决定直接解除链接或先递归清理子项。常规删除失败后，
// 仅对只读且非重解析点的对象尝试兼容路径。
func (r *windowsCacheRemoval) remove(parent windows.Handle, name, path string, link bool) error {
	if link {
		// 不读取或打开重解析目标。即使条目属性不可读，父目录权限仍可能允许直接删除链接本身。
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

// removeChildren 在核实过的目录句柄上枚举并逐个移除子项。
// 首次遭遇拒绝访问时可调整一次父目录权限并重试该项。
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

// removeReadonly 优先使用无需更改只读位的删除方式。若必须调整权限或属性，
// 先确认所有硬链接都属于当前隔离子树，再次核对句柄身份和链接数。
func (r *windowsCacheRemoval) removeReadonly(parent windows.Handle, name string, info windows.ByHandleFileInformation) error {
	const unlinkWithAttrs = windows.DELETE | windows.FILE_WRITE_ATTRIBUTES
	writable, err := openSameWindowsCacheEntry(parent, name, unlinkWithAttrs, info)
	if err == nil {
		if unlinkErr := unlinkWindowsCacheEntry(writable, info.FileAttributes); unlinkErr == nil {
			return windows.CloseHandle(writable)
		}
		windows.CloseHandle(writable)
	}
	// 部分旧版 NTFS 即使忽略只读属性也要求写属性权限。只要文件还有隔离范围外的名称，
	// 就不能放宽其权限或清除只读位。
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
	// 兼容缺少忽略只读标志的系统。前面已确认对象及其所有链接归属，时间字段保留零值，
	// 只改属性而不改时间戳。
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

// grantWindowsReadonlyRemoval 为旧版只读条目补足清理权限。
// 普通文件须再次核对身份、链接数量及重解析标志，目录使用专用的删除权限模板。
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

// inventoryLinks 按文件身份统计隔离子树中实际可见的硬链接名称，不跟随重解析点。
// 只有处理多链接只读对象时才需要这次额外遍历。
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

// unlinkWindowsCacheEntry 优先请求支持忽略只读属性的扩展删除操作。系统不支持时，
// 普通条目可用旧接口，仍为只读的条目交回上层核实后处理。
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
