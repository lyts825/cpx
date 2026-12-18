//go:build !windows && !linux

package cli

import "os"

// isConsole 在缺少专用终端探测实现的平台上以字符设备作为近似判断，
// 无法读取文件状态时视为非终端。
func isConsole(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// enableVirtualTerminal 这些平台没有额外的控制台初始化步骤，
// 直接允许调用方使用已选的终端样式。
func enableVirtualTerminal(_ *os.File) bool {
	return true
}
