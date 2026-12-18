//go:build !windows

package platform

// executableProcessPath 让可执行文件与工作目录共用宿主的路径处理规则。
func executableProcessPath(path, root string) (string, func() error, error) {
	return ShortProcessPath(path, root)
}

// ShortProcessPath 直接返回原始路径。当前平台无需创建启动别名，也无需额外清理。
func ShortProcessPath(path, _ string) (string, func() error, error) {
	return path, nil, nil
}
