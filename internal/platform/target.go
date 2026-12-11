package platform

import "runtime"

const (
	MSVCTarget    = "x86_64-pc-windows-msvc"
	WindowsTarget = "x86_64-w64-windows-gnu"
	LinuxTarget   = "x86_64-unknown-linux-gnu"
	MacOSTarget   = "arm64-apple-macos"
)

// HostTarget returns the native target triple on a supported host.
func HostTarget() string {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "windows/amd64":
		return WindowsTarget
	case "linux/amd64":
		return LinuxTarget
	case "darwin/arm64":
		return MacOSTarget
	default:
		return ""
	}
}
