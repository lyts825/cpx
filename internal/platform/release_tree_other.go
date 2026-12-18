//go:build !windows

package platform

import "os"

// CreateReleaseDirectory 为已验证的发布文件创建独立目录，仅向所有者申请读写和执行权限。
func CreateReleaseDirectory(path string) error { return os.Mkdir(path, 0o700) }
