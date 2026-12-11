// Package bininspect reads native runtime images without loading them.
package bininspect

import (
	"fmt"
	"strconv"
	"strings"

	"cpx/internal/platform"
)

type Image struct {
	Imports, Search            []string
	Identity, MinimumOS, GLIBC string
	Signature                  bool
}

func Inspect(target, filename string, executable bool) (Image, error) {
	switch target {
	case platform.WindowsTarget, platform.MSVCTarget:
		return inspectPE(filename, executable)
	case platform.LinuxTarget:
		return inspectELF(filename, executable)
	case platform.MacOSTarget:
		return inspectMachO(filename, executable)
	default:
		return Image{}, fmt.Errorf("unsupported binary target %q", target)
	}
}

func SystemImport(target, name string) bool {
	switch target {
	case platform.WindowsTarget, platform.MSVCTarget:
		return platform.WindowsSystemDLL(name)
	case platform.LinuxTarget:
		switch name {
		case "ld-linux-x86-64.so.2", "libanl.so.1", "libBrokenLocale.so.1", "libc.so.6", "libdl.so.2", "libm.so.6",
			"libpthread.so.0", "libresolv.so.2", "librt.so.1", "libutil.so.1":
			return true
		}
	case platform.MacOSTarget:
		if platform.DarwinSystemFramework(name) {
			return true
		}
		switch name {
		case "/usr/lib/libSystem.B.dylib", "/usr/lib/libc++.1.dylib", "/usr/lib/libc++abi.dylib",
			"/usr/lib/libicucore.A.dylib", "/usr/lib/libiconv.2.dylib", "/usr/lib/libobjc.A.dylib",
			"/usr/lib/libresolv.9.dylib", "/usr/lib/libz.1.dylib":
			return true
		}
	}
	return false
}

func ValidateBaseline(target, compilerTarget, filename string, image Image) error {
	var baseline, required, system string
	var ok bool
	switch target {
	case platform.LinuxTarget:
		_, baseline, ok = strings.Cut(compilerTarget, "-gnu.")
		required, system = image.GLIBC, "glibc"
	case platform.MacOSTarget:
		_, baseline, ok = strings.Cut(compilerTarget, "-macos.")
		required, system = image.MinimumOS, "macOS"
	}
	if !ok || required == "" {
		return nil
	}
	limit, err := parseVersion(baseline)
	if err != nil {
		return fmt.Errorf("invalid deployment baseline in compiler target %q: %w", compilerTarget, err)
	}
	actual, err := parseVersion(required)
	if err != nil {
		return err
	}
	if actual.newerThan(limit) {
		return fmt.Errorf("%s requires %s %s above the deployment baseline %s", filename, system, required, baseline)
	}
	return nil
}

type version [3]uint64

func parseVersion(value string) (version, error) {
	var result version
	parts := strings.Split(value, ".")
	if len(parts) < 2 || len(parts) > len(result) {
		return result, fmt.Errorf("invalid version %q", value)
	}
	for i, part := range parts {
		number, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return result, fmt.Errorf("invalid version %q", value)
		}
		result[i] = number
	}
	return result, nil
}

func (v version) newerThan(other version) bool {
	for i, value := range v {
		if value != other[i] {
			return value > other[i]
		}
	}
	return false
}
