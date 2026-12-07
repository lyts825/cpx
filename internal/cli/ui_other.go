//go:build !windows && !linux && !darwin

package cli

import "os"

func isConsole(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func enableVirtualTerminal(_ *os.File) bool {
	return true
}
