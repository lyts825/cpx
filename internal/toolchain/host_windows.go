package toolchain

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// ucrtExport 从 System32 解析 UCRT 入口，避免工作目录或 PATH 中的同名 DLL 影响宿主检查。
var ucrtExport = windows.NewLazySystemDLL("ucrtbase.dll").NewProc("__acrt_iob_func")

// checkHost 读取 Windows 实际版本，并以系统 UCRT 的指定导出能否解析来检查运行条件。
func checkHost(*index) error {
	version := windows.RtlGetVersion()
	return checkWindowsBaseline(version.MajorVersion, version.MinorVersion, version.BuildNumber, ucrtExport.Find)
}

// checkWindowsBaseline 先检查系统发行版本门槛，再单独检查通用 C 运行库，
// 两类不兼容分别报告。
func checkWindowsBaseline(major, minor, build uint32, checkUCRT func() error) error {
	const windows10RTM = 10240
	if major < 10 || major == 10 && minor == 0 && build < windows10RTM {
		return fmt.Errorf("this toolchain requires Windows 10 or Windows Server 2016 or later. Host version is %d.%d.%d",
			major, minor, build)
	}
	if err := checkUCRT(); err != nil {
		return fmt.Errorf("this toolchain requires the Windows system Universal CRT ucrtbase.dll: %w", err)
	}
	return nil
}
