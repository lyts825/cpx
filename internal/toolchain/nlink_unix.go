//go:build linux || darwin

package toolchain

import (
	"os"
	"syscall"
)

func openToolchainFile(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func fileLinkCount(file *os.File) (uint32, error) {
	var info syscall.Stat_t
	err := syscall.Fstat(int(file.Fd()), &info)
	return uint32(info.Nlink), err
}
