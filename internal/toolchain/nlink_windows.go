package toolchain

import (
	"os"

	"golang.org/x/sys/windows"
)

// openToolchainFile 通过受限安装根打开文件，文件身份和属性由通用校验流程复核。
func openToolchainFile(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

// fileLinkCount 查询正在验证的 Windows 文件句柄所对应的链接总数，无需再按路径打开。
func fileLinkCount(file *os.File) (uint32, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	return info.NumberOfLinks, err
}
