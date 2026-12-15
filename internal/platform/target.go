package platform

import "runtime"

const (
	MSVCTarget        = "x86_64-pc-windows-msvc"
	WindowsTarget     = "x86_64-w64-windows-gnu"
	LinuxTarget       = "x86_64-unknown-linux-gnu"
	WASITarget        = "wasm32-wasip1"
	WASIThreadsTarget = "wasm32-wasip1-threads"
)

// IsWASI reports whether this target runs as a WASI command on either host.
func IsWASI(target string) bool {
	return target == WASITarget || target == WASIThreadsTarget
}

// WASILinkArgs specifies the same memory contract for builds and compiler shims.
func WASILinkArgs(target string) []string {
	switch target {
	case WASIThreadsTarget:
		return []string{"-Wl,--initial-memory=67108864", "-Wl,--max-memory=67108864", "-Wl,--import-memory", "-Wl,--export-memory"}
	case WASITarget:
		return []string{"-Wl,--max-memory=67108864"}
	}
	return nil
}

// HostTarget returns the native target triple on a supported host.
func HostTarget() string {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "windows/amd64":
		return WindowsTarget
	case "linux/amd64":
		return LinuxTarget
	default:
		return ""
	}
}
