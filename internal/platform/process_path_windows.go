package platform

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// ShortProcessPath 为过长的启动路径创建临时目录别名，不移动任何实际内容。
// 即使带有 Win32 扩展路径前缀，CreateProcessW 也可能拒绝过长的工作目录。
func ShortProcessPath(path, root string) (string, func() error, error) {
	if pathLength(path) < maxProcessPath {
		return path, nil, nil
	}
	return aliasProcessPath(path, root)
}

// maxProcessPath 为启动路径预留的长度边界，以 UTF-16 代码单元计。
const maxProcessPath = 248

// executableProcessPath 除长度外还检查工具根能否逐级解析，必要时用临时别名启动程序。
func executableProcessPath(path, root string) (string, func() error, error) {
	if root != "" {
		// Windows 可以打开挂载路径，但联接中记录的目标不一定能按路径解析，
		// 直接用这种写法启动 LLVM 工具可能失败。
		if _, err := filepath.EvalSymlinks(root); err != nil {
			if info, statErr := os.Stat(root); statErr == nil && info.IsDir() {
				return aliasProcessPath(path, root)
			}
		}
	}
	return ShortProcessPath(path, root)
}

// aliasProcessPath 将根目录映射到短路径并保留根下的相对结构。
// 确认路径没有逃出根目录后才创建别名，返回的清理函数只删除别名及其临时父目录。
func aliasProcessPath(path, root string) (string, func() error, error) {
	if root == "" {
		root = filepath.Dir(path)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", nil, err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", nil, fmt.Errorf("process path %q is outside alias root %q", path, root)
	}
	parent, err := shortProcessTemp(rel, maxProcessPath)
	if err != nil {
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			// 末级目录名本身过长时，直接为该目录创建别名，省去相对路径后缀。
			root, rel = path, "."
			parent, err = shortProcessTemp(rel, maxProcessPath)
		}
	}
	if err != nil {
		return "", nil, fmt.Errorf("cannot create a short process path for %s: %w", path, err)
	}
	alias := filepath.Join(parent, "d")
	if err := createDirectoryAlias(alias, root); err != nil {
		return "", nil, errors.Join(fmt.Errorf("alias process directory %s: %w", root, err), Remove(parent))
	}
	return filepath.Join(alias, rel), func() error {
		return errors.Join(Remove(alias), Remove(parent))
	}, nil
}

// shortProcessTemp 从宿主临时目录及用户目录中选择可写且足够短的位置，
// 创建后还要按解析出的真实路径复核长度。
func shortProcessTemp(suffix string, limit int) (string, error) {
	temp := os.TempDir()
	// 经清理的环境可能没有 TEMP 或用户配置变量，
	// GetTempPath 会退回通常不可写的 Windows 系统目录。
	local, _ := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, windows.KF_FLAG_DEFAULT)
	profile, _ := windows.KnownFolderPath(windows.FOLDERID_Profile, windows.KF_FLAG_DEFAULT)
	system, _ := windows.GetWindowsDirectory()
	candidates := []string{temp}
	if local != "" {
		candidates = append(candidates, filepath.Join(local, "Temp"), local)
	}
	candidates = append(candidates, profile)
	var errs error
	for _, dir := range candidates {
		// 为 MkdirTemp 最多十位的十进制随机后缀预留空间。
		if dir == "" || strings.EqualFold(filepath.Clean(dir), filepath.Clean(system)) ||
			pathLength(filepath.Join(dir, "cpx-1234567890", "d", suffix)) >= limit {
			continue
		}
		path, err := os.MkdirTemp(dir, "cpx-")
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil && pathLength(filepath.Join(resolved, "d", suffix)) < limit {
			return resolved, nil
		}
		errs = errors.Join(errs, err, Remove(path))
	}
	return "", errors.Join(errors.New("no writable short Windows temporary directory"), errs)
}

// pathLength 按 Windows API 使用的 UTF-16 代码单元计数，
// 避免把 UTF-8 字节数误当作路径长度。
func pathLength(path string) int {
	return len(utf16.Encode([]rune(path)))
}

// createDirectoryAlias 创建指向现有目录的别名。若设置联接失败，移除为其创建的空目录。
func createDirectoryAlias(alias, target string) error {
	// UNC 目标需要目录符号链接。本地目录可用 NTFS 联接，无需符号链接特权。
	if strings.HasPrefix(target, `\\?\UNC\`) {
		target = `\\` + target[len(`\\?\UNC\`):]
	} else {
		target = strings.TrimPrefix(target, `\\?\`)
	}
	name, err := windowsPath(alias)
	if err != nil {
		return err
	}
	if strings.HasPrefix(target, `\\`) {
		dest, err := windowsPath(target)
		if err != nil {
			return err
		}
		const allowUnprivilegedCreate = 0x2 // SYMBOLIC_LINK_FLAG_ALLOW_UNPRIVILEGED_CREATE
		return windows.CreateSymbolicLink(name, dest, windows.SYMBOLIC_LINK_FLAG_DIRECTORY|allowUnprivilegedCreate)
	}
	if err := os.Mkdir(alias, 0o700); err != nil {
		return err
	}
	if err := setDirectoryJunction(name, target); err != nil {
		return errors.Join(err, Remove(alias))
	}
	return nil
}

// setDirectoryJunction 将新目录设置为指向本地目标的联接，
// 写入前检查重解析缓冲区是否超过系统上限。
func setDirectoryJunction(name *uint16, target string) error {
	substitute, err := windows.UTF16FromString(`\??\` + target)
	if err != nil {
		return err
	}
	// REPARSE_DATA_BUFFER 采用空显示名和以 NUL 结束的替代路径。
	// 路径偏移量相对 PathBuffer 起点，以字节计。
	const headerSize = 16
	data := make([]byte, headerSize+2*len(substitute)+2)
	if len(data) > windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE {
		return fmt.Errorf("process directory is too long for a junction")
	}
	binary.LittleEndian.PutUint32(data[0:], windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(data[4:], uint16(len(data)-8))
	binary.LittleEndian.PutUint16(data[10:], uint16(2*(len(substitute)-1)))
	binary.LittleEndian.PutUint16(data[12:], uint16(2*len(substitute)))
	for i, word := range substitute {
		binary.LittleEndian.PutUint16(data[headerSize+2*i:], word)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	var returned uint32
	err = windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &data[0], uint32(len(data)), nil, 0, &returned, nil)
	return errors.Join(err, windows.CloseHandle(h))
}
