package actioncache

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func resolvePath(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return resolveOpenPath(file, nil)
}

func openDependency(path string) (*os.File, error) { return os.Open(path) }

func resolveOpenPath(file *os.File, _ os.FileInfo) (string, error) {
	// Ask Windows where this open landed. Resolving each junction from its
	// reparse data can disagree with the open for mounted paths.
	var initial [256]uint16
	buffer := initial[:]
	for {
		size, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], uint32(len(buffer)), 0)
		if err != nil {
			return "", err
		}
		if int(size) >= len(buffer) {
			buffer = make([]uint16, size+1)
			continue
		}
		resolved := windows.UTF16ToString(buffer[:size])
		if tail, ok := strings.CutPrefix(resolved, "\\\\?\\UNC\\"); ok {
			resolved = "\\\\" + tail
		} else {
			resolved = strings.TrimPrefix(resolved, "\\\\?\\")
		}
		return filepath.Clean(resolved), nil
	}
}
