package toolchain

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// Resolve the export from System32, independent of PATH and the working directory.
var ucrtExport = windows.NewLazySystemDLL("ucrtbase.dll").NewProc("__acrt_iob_func")

func checkHost(*index) error {
	version := windows.RtlGetVersion()
	return checkWindowsBaseline(version.MajorVersion, version.MinorVersion, version.BuildNumber, ucrtExport.Find)
}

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
