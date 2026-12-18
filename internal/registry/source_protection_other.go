//go:build !windows

package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// setSourceProtection 根据封存状态设置源码权限。解除封存时仅给所有者补回写入位。
func setSourceProtection(path string, mode fs.FileMode, seal bool) error {
	want := protectedSourceMode(mode)
	if !seal {
		want |= 0o200
	}
	return os.Chmod(path, want)
}

// verifySourceProtection 要求权限与按类型推导出的只读模式一致，
// 同时拒绝 setuid、setgid 和粘滞位。
func verifySourceProtection(path string, mode fs.FileMode) error {
	if mode.Perm() != protectedSourceMode(mode) || mode&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		return fmt.Errorf("source protection changed at %q", path)
	}
	return nil
}

// verifySourceEnvelope 在此平台无需检查 Windows 对象外层的访问控制表，
// 源码内容和只读权限由树扫描验证。
func verifySourceEnvelope(string) error { return nil }

// openTree 拒绝误用仅为 Windows 设计的句柄保留流程，其他宿主通过常规目录接口读取清单。
func (*sourcePins) openTree(string) ([]byte, *os.File, error) {
	return nil, nil, fmt.Errorf("source pins are only used on Windows")
}

// scanTree 提示调用方改用通用的封存目录扫描，此平台不使用 Windows 文件句柄保护。
func (*sourcePins) scanTree(*os.File) (tree, error) {
	return nil, fmt.Errorf("source pins are only used on Windows")
}

// removeCacheTree 先打开父目录根，后续递归只通过相对该根的条目名称访问缓存子树。
func removeCacheTree(path string) error {
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer parent.Close()
	return removeCacheEntry(parent, filepath.Base(path))
}

// removeCacheEntry 非目录条目直接移除。对真实目录先确认打开前后文件身份一致，
// 再补齐所有者权限并自底向上清理子项。
func removeCacheEntry(parent *os.Root, name string) error {
	info, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return parent.Remove(name)
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("cache directory changed: %q", dir.Name())
	}
	if mode := opened.Mode().Perm(); mode&0o700 != 0o700 {
		if err := dir.Chmod(".", mode|0o700); err != nil {
			return err
		}
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := removeCacheEntry(dir, entry.Name()); err != nil {
			return err
		}
	}
	return parent.Remove(name)
}
