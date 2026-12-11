package platform

import (
	"regexp"
	"strings"
)

var (
	systemLibraryName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*$`)
	frameworkName     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
)

const (
	DarwinSDKDirectory       = "lib/libc/darwin"
	DarwinFrameworkDirectory = DarwinSDKDirectory + "/System/Library/Frameworks"
)

// ParseSystemLibrary preserves the sys: prefix and recognizes system
// framework declarations separately from ordinary linker library names.
func ParseSystemLibrary(value string) (name string, framework, valid bool) {
	value = strings.TrimPrefix(value, "sys:")
	if name, found := strings.CutPrefix(value, "framework:"); found {
		return name, true, frameworkName.MatchString(name)
	}
	return value, false, systemLibraryName.MatchString(value) && !strings.HasSuffix(value, ".")
}

var darwinFrameworkVersion = map[string]string{
	"AppKit": "C", "CoreFoundation": "A", "CoreGraphics": "A", "CoreServices": "A",
	"Foundation": "C", "IOKit": "A", "Metal": "A", "Security": "A", "SystemConfiguration": "A",
}

func DarwinFrameworkStub(name string) (string, bool) {
	if _, ok := darwinFrameworkVersion[name]; !ok {
		return "", false
	}
	return DarwinFrameworkDirectory + "/" + name + ".framework/" + name + ".tbd", true
}

func DarwinSystemFramework(installName string) bool {
	const prefix = "/System/Library/Frameworks/"
	path, ok := strings.CutPrefix(installName, prefix)
	if !ok {
		return false
	}
	framework, tail, ok := strings.Cut(path, "/")
	name, extension := strings.CutSuffix(framework, ".framework")
	version, baseline := darwinFrameworkVersion[name]
	return ok && extension && baseline && (tail == name || tail == "Versions/"+version+"/"+name)
}

func WindowsSystemDLL(name string) bool {
	switch strings.ToLower(name) {
	case "advapi32.dll", "bcrypt.dll", "cfgmgr32.dll", "combase.dll", "comctl32.dll", "comdlg32.dll",
		"credui.dll", "crypt32.dll", "cryptui.dll", "d2d1.dll", "d3d11.dll", "d3d12.dll", "dnsapi.dll",
		"dwmapi.dll", "dwrite.dll", "dxgi.dll", "gdi32.dll", "hid.dll", "imm32.dll", "iphlpapi.dll",
		"kernel32.dll", "kernelbase.dll", "mpr.dll", "msimg32.dll", "msvcrt.dll", "netapi32.dll",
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
