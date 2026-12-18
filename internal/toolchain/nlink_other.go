//go:build !linux && !windows

package toolchain

import (
	"fmt"
	"os"
)

// openToolchainFile 使用宿主提供的目录根接口读取安装文件，
// 保持与其他平台相同的相对路径边界。
func openToolchainFile(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

// fileLinkCount 在无法查验硬链接数的宿主上明确报错，避免缺少该项证据时通过全量验证。
func fileLinkCount(_ *os.File) (uint32, error) {
	return 0, fmt.Errorf("toolchain hard link verification is unavailable on this host")
}
