//go:build linux

package toolchain

import (
	"os"
	"syscall"
)

// openToolchainFile 在安装根内以只读、非阻塞方式打开文件，拒绝跟随末级符号链接，
// 避免文件被替换成管道后阻塞。
func openToolchainFile(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// fileLinkCount 直接从已打开的描述符读取硬链接数，确保统计对象与正在验证的文件相同。
func fileLinkCount(file *os.File) (uint32, error) {
	var info syscall.Stat_t
	err := syscall.Fstat(int(file.Fd()), &info)
	return uint32(info.Nlink), err
}
