//go:build !windows

package actioncache

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

func resolvePath(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}

func openDependency(path string) (*os.File, error) {
	// A file replaced by a FIFO must not block before the regular-file check.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func resolveOpenPath(file *os.File, opened os.FileInfo) (string, error) {
	if runtime.GOOS == "linux" {
		resolved, err := os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(file.Fd()), 10))
		if err == nil && filepath.IsAbs(resolved) {
			if strings.HasSuffix(resolved, " (deleted)") {
				info, err := os.Stat(resolved)
				if err != nil || !os.SameFile(info, opened) {
					return "", os.ErrNotExist
				}
			}
			return filepath.Clean(resolved), nil
		}
	}
	// /proc can be unavailable. The caller also checks that the original
	// pathname still denotes the opened file after reading it.
	return resolvePath(file.Name())
}
