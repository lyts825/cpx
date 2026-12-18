//go:build linux

package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

// isConsole 通过终端窗口尺寸查询是否成功识别 Linux 终端，普通文件或管道不支持该查询。
func isConsole(f *os.File) bool {
	_, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	return err == nil
}

// enableVirtualTerminal Linux 终端无需额外切换控制台模式，颜色策略仍由调用方决定。
func enableVirtualTerminal(_ *os.File) bool {
	return true
}
