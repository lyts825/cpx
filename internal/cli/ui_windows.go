//go:build windows

package cli

import (
	"os"

	"golang.org/x/sys/windows"
)

// isConsole 通过读取控制台模式识别 Windows 控制台句柄，重定向的文件或管道会返回失败。
func isConsole(f *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}

// enableVirtualTerminal 在保留现有控制台模式位的前提下启用虚拟终端处理。
// 无法查询或设置模式时通知自动配色逻辑停用颜色。
func enableVirtualTerminal(f *os.File) bool {
	handle := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return false
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	return windows.SetConsoleMode(handle, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
