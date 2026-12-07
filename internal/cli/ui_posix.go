//go:build linux || darwin

package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

func isConsole(f *os.File) bool {
	_, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	return err == nil
}

func enableVirtualTerminal(_ *os.File) bool {
	return true
}
