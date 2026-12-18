package platform

import (
	"regexp"
	"strings"
)

// systemLibraryName 限制系统库标识符的首字符和后续字符，
// 排除路径分隔符及以短横线开头的选项。
var systemLibraryName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*$`)

// ParseSystemLibrary 去掉可选的 sys: 前缀，验证名称字符及末尾句点。
// 调用方应先检查返回的布尔值，再将名称传入链接阶段。
func ParseSystemLibrary(value string) (string, bool) {
	value = strings.TrimPrefix(value, "sys:")
	return value, systemLibraryName.MatchString(value) && !strings.HasSuffix(value, ".")
}

// WASISystemLibrary 只允许固定版本 WASI 系统根目录提供的静态库。
// 模拟库在应用内实现相关接口，不授予宿主进程访问权，pthread 仅供线程目标使用。
func WASISystemLibrary(target, name string) bool {
	if !IsWASI(target) {
		return false
	}
	switch name {
	case "c", "m", "wasi-emulated-getpid", "wasi-emulated-mman", "wasi-emulated-process-clocks", "wasi-emulated-signal":
		return true
	case "pthread":
		return target == WASIThreadsTarget
	}
	return false
}

// WindowsSystemDLL 忽略大小写匹配已知系统 DLL 与 API 集名称。
// 未列入清单的依赖需要由上层继续检查。
func WindowsSystemDLL(name string) bool {
	switch strings.ToLower(name) {
	case "advapi32.dll", "bcrypt.dll", "cfgmgr32.dll", "combase.dll", "comctl32.dll", "comdlg32.dll",
		"credui.dll", "crypt32.dll", "cryptui.dll", "d2d1.dll", "d3d11.dll", "d3d12.dll", "dnsapi.dll",
		"dwmapi.dll", "dwrite.dll", "dxgi.dll", "gdi32.dll", "hid.dll", "imm32.dll", "iphlpapi.dll",
		"kernel32.dll", "kernelbase.dll", "mpr.dll", "msimg32.dll", "msvcrt.dll", "mswsock.dll", "netapi32.dll",
		"normaliz.dll", "ntdll.dll", "ole32.dll", "oleaut32.dll", "propsys.dll", "psapi.dll", "rasapi32.dll",
		"rpcrt4.dll", "secur32.dll", "sensapi.dll", "setupapi.dll", "shcore.dll", "shell32.dll", "shlwapi.dll",
		"ucrtbase.dll", "user32.dll", "userenv.dll", "uxtheme.dll", "version.dll", "winhttp.dll", "wininet.dll",
		"winmm.dll", "wintrust.dll", "ws2_32.dll", "wtsapi32.dll",
		"api-ms-win-core-console-l1-1-0.dll", "api-ms-win-core-datetime-l1-1-0.dll", "api-ms-win-core-debug-l1-1-0.dll",
		"api-ms-win-core-errorhandling-l1-1-0.dll", "api-ms-win-core-fibers-l1-1-0.dll", "api-ms-win-core-fibers-l1-1-1.dll",
		"api-ms-win-core-file-l1-1-0.dll", "api-ms-win-core-file-l1-2-0.dll", "api-ms-win-core-file-l2-1-0.dll",
		"api-ms-win-core-handle-l1-1-0.dll", "api-ms-win-core-heap-l1-1-0.dll", "api-ms-win-core-interlocked-l1-1-0.dll",
		"api-ms-win-core-kernel32-legacy-l1-1-1.dll", "api-ms-win-core-libraryloader-l1-1-0.dll", "api-ms-win-core-localization-l1-2-0.dll",
		"api-ms-win-core-memory-l1-1-0.dll", "api-ms-win-core-namedpipe-l1-1-0.dll", "api-ms-win-core-processenvironment-l1-1-0.dll",
		"api-ms-win-core-processthreads-l1-1-0.dll", "api-ms-win-core-processthreads-l1-1-1.dll", "api-ms-win-core-profile-l1-1-0.dll",
		"api-ms-win-core-rtlsupport-l1-1-0.dll", "api-ms-win-core-string-l1-1-0.dll", "api-ms-win-core-synch-l1-1-0.dll",
		"api-ms-win-core-synch-l1-2-0.dll", "api-ms-win-core-sysinfo-l1-1-0.dll", "api-ms-win-core-sysinfo-l1-2-0.dll",
		"api-ms-win-core-timezone-l1-1-0.dll", "api-ms-win-core-util-l1-1-0.dll",
		"api-ms-win-crt-conio-l1-1-0.dll", "api-ms-win-crt-convert-l1-1-0.dll",
		"api-ms-win-crt-environment-l1-1-0.dll", "api-ms-win-crt-filesystem-l1-1-0.dll",
		"api-ms-win-crt-heap-l1-1-0.dll", "api-ms-win-crt-locale-l1-1-0.dll",
		"api-ms-win-crt-math-l1-1-0.dll", "api-ms-win-crt-multibyte-l1-1-0.dll",
		"api-ms-win-crt-private-l1-1-0.dll", "api-ms-win-crt-process-l1-1-0.dll",
		"api-ms-win-crt-runtime-l1-1-0.dll", "api-ms-win-crt-stdio-l1-1-0.dll",
		"api-ms-win-crt-string-l1-1-0.dll", "api-ms-win-crt-time-l1-1-0.dll",
		"api-ms-win-crt-utility-l1-1-0.dll":
		return true
	default:
		return false
	}
}
