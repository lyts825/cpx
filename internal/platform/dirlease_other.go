//go:build !windows && !linux && !dragonfly && !freebsd && !netbsd && !openbsd

package platform

import "errors"

// TryDirectoryLease 为已有目录提供与其他平台一致的租约入口，在缺少实现的宿主上明确报错。
func TryDirectoryLease(path string) (func() error, bool, error) {
	return tryDirectoryLease(path, false)
}

// tryDirectoryLease 无法保证目录互斥时报告不支持，
// 调用方不能将其当作其他进程占用并无限重试。
func tryDirectoryLease(string, bool) (func() error, bool, error) {
	return nil, false, errors.New("directory leases are unavailable on this host")
}
