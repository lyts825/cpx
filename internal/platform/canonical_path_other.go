//go:build !windows

package platform

import "path/filepath"

// CanonicalPath 解析已有条目路径中的符号链接，路径不存在或解析失败时返回文件系统错误。
func CanonicalPath(name string) (string, error) {
	return filepath.EvalSymlinks(name)
}
