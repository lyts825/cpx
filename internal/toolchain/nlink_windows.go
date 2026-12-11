package toolchain

import (
	"os"

	"golang.org/x/sys/windows"
)

func openToolchainFile(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

func fileLinkCount(file *os.File) (uint32, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	return info.NumberOfLinks, err
}
