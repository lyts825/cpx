package platform

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

const fileAddSubdirectory = windows.FILE_APPEND_DATA // 目录的新增子目录权限使用同一位。

// renameFile 用允许替换并请求写穿的移动操作更新目标文件。
func renameFile(from, to string) error {
	return moveFile(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

// publishNewFile 不设置替换标志，避免覆盖并发创建的同名目标。
func publishNewFile(from, to string) error {
	return moveFile(from, to, windows.MOVEFILE_WRITE_THROUGH)
}

// publishDirectoryStage 用禁止替换的方式发布暂存目录，
// 并单独处理目录移动可能遇到的短暂占用。
func publishDirectoryStage(from, to string) error {
	return retryDirectoryPublication(from, to, publishNewFile)
}

// retryDirectoryPublication 先按通用规则重试。若最终仍被拒绝访问，
// 只在目标缺失、权限足够且源和目标父目录同卷时再试一次。
func retryDirectoryPublication(from, to string, move func(string, string) error) error {
	err := retryFileOperation(func() error { return move(from, to) })
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return err
	}
	// 引发共享冲突的句柄可能已在探测前关闭。这次额外重试只适用于最终发布，
	// 仍然不能覆盖现有目标。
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

// moveFile 为 MoveFileEx 转换两个路径。失败时保留原始路径和错误，
// 供上层进一步区分权限与共享冲突。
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

// syncDirectory 在 Windows 上无需额外操作。Win32 缺少目录 fsync，
// 移动操作已通过 MOVEFILE_WRITE_THROUGH 请求写穿。
func syncDirectory(string) error {
	return nil
}

// retryableFileError 判断文件操作是否值得重试。直接识别共享和锁冲突，
// 对笼统的拒绝访问错误再检查相关路径。
func retryableFileError(err error) bool {
	if sharingConflict(err) {
		return true
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return false
	}
	// 访问控制表或文件属性也可能永久拒绝访问。只请求打开相关路径来探测删除共享情况，
	// 不修改条目。
	var link *os.LinkError
	if errors.As(err, &link) {
		return renameSharingConflict(link.Old, link.New)
	}
	var path *os.PathError
	return errors.As(err, &path) && sharingConflict(probeFileAccess(path.Path, windows.DELETE))
}

// sharingConflict 区分 Windows 明确报告的共享或锁冲突与普通访问错误。
func sharingConflict(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// renameSharingConflict 先检查移动两端的共享情况。只有源目录本身可操作且目标缺失时，
// 才继续排查子项占用。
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
	// 对目录而言 FILE_APPEND_DATA 对应创建子目录的权限。目标父目录明确拒绝该权限时，
	// 不能因源子项忙碌而反复重试。
	if err := probeFileAccess(filepath.Dir(to), fileAddSubdirectory); err != nil {
		return false
	}
	return directorySharingConflict(from)
}

// directorySharingConflict 查找源目录下禁止共享删除的句柄。
// 此类句柄可能让整个目录的移动只报拒绝访问。
func directorySharingConflict(root string) bool {
	// 广度优先检查最多 128 个条目，跳过重解析点，只有明确发现共享冲突才允许重试。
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

// fileAttributes 通过支持长路径的 Win32 接口读取目录、只读和重解析点等属性。
func fileAttributes(path string) (uint32, error) {
	name, err := windowsPath(path)
	if err != nil {
		return 0, err
	}
	return windows.GetFileAttributes(name)
}

// probeFileAccess 临时以指定权限打开路径后立即关闭，探测访问能力而不执行实际改名或删除。
func probeFileAccess(path string, access uint32) error {
	handle, err := openFileForAccess(path, access)
	if err != nil {
		return err
	}
	return windows.CloseHandle(handle)
}

// directoryVolumeWithAccess 在同一个句柄上验证访问权限、目录属性和卷序列号。
// 只读目录、重解析点及无法识别的卷都不参与额外重试。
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

// openFileForAccess 打开现有条目本身，允许其他进程共享读、写和删除，
// 避免探测操作引入新的占用。
func openFileForAccess(path string, access uint32) (windows.Handle, error) {
	name, err := windowsPath(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

// windowsPath 转换为 Win32 所需的绝对 UTF-16 路径。
// 为较长的本地路径和 UNC 路径分别添加扩展前缀，保留已有设备路径。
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
