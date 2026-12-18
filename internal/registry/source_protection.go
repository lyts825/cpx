package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// sourcePins 汇集构建期间为已验证源码保留的文件和目录句柄，当前只在 Windows 上使用。
type sourcePins struct {
	files []*os.File
}

// close 按打开顺序的逆序释放句柄，先关闭子项再关闭父目录。允许未启用保护或已清空的集合。
func (p *sourcePins) close() error {
	if p == nil {
		return nil
	}
	var err error
	for _, file := range slices.Backward(p.files) {
		err = errors.Join(err, file.Close())
	}
	p.files = nil
	return err
}

// protectedSourceMode 将目录和可执行文件设为只读可执行，普通数据文件只保留读权限。
func protectedSourceMode(mode fs.FileMode) fs.FileMode {
	if mode.IsDir() || mode.Perm()&0o111 != 0 {
		return 0o555
	}
	return 0o444
}

// sealSource 收集实际目录和常规文件，跳过符号链接本身，再应用各平台的只读保护。
func sealSource(root string) error {
	type entry struct {
		path string
		mode fs.FileMode
	}
	var entries []entry
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		stat, err := d.Info()
		if err != nil {
			return err
		}
		if !stat.IsDir() && !stat.Mode().IsRegular() {
			return fmt.Errorf("unsupported source entry %q", path)
		}
		entries = append(entries, entry{path: path, mode: stat.Mode()})
		return nil
	}); err != nil {
		return err
	}
	// 先封存子项，最后再限制父目录权限，避免提前失去修改子项所需的访问权。
	for _, entry := range slices.Backward(entries) {
		if err := setSourceProtection(entry.path, entry.mode, true); err != nil {
			return fmt.Errorf("seal source entry %q: %w", entry.path, err)
		}
	}
	return nil
}

// removeSourceObject 只清理确认存在的普通源码对象目录，目录已经消失时视为清理成功。
func removeSourceObject(dir string) error {
	if err := requireSourceDirectory(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return RemoveCacheTree(dir)
}

// RemoveCacheTree 移除已隔离的缓存子树。调用方必须先确认路径归属或将其移出使用区域。
// 链接只移除条目本身，清理时不能沿链接修改外部对象权限。
func RemoveCacheTree(path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if path == filepath.Dir(path) {
		return fmt.Errorf("cannot remove filesystem root %q", path)
	}
	if err := removeCacheTree(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// requireSourceDirectory 通过 Lstat 检查源码缓存路径本身是目录，不接受指向目录的符号链接。
func requireSourceDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid source cache directory %q", path)
	}
	return nil
}
