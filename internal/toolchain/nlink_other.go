//go:build !darwin && !linux && !windows

package toolchain

import (
	"fmt"
	"os"
)

func openToolchainFile(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

func fileLinkCount(_ *os.File) (uint32, error) {
	return 0, fmt.Errorf("toolchain hard link verification is unavailable on this host")
}
