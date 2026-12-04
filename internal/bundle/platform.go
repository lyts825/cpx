package bundle

import (
	"fmt"
	"path"
	"strconv"
	"strings"

	osplatform "cpx/internal/platform"
)

type platform int

const (
	unknown platform = iota
	windows
	linux
	darwin
)

func platformFor(target string) (platform, error) {
	switch target {
	case "x86_64-w64-windows-gnu":
		return windows, nil
	case "x86_64-unknown-linux-gnu":
		return linux, nil
	case "arm64-apple-macos":
		return darwin, nil
	default:
		return unknown, fmt.Errorf("unsupported bundle target %q", target)
	}
}

func (p platform) key(name string) string {
	if p == windows {
		return strings.ToLower(name)
	}
	return name
}

// Library names in these lists belong to the supported OS baselines. In
// particular, a shared C++ runtime is part of the OS baseline only on macOS.
func (p platform) isSystem(name string) bool {
	switch p {
	case windows:
		return osplatform.WindowsSystemDLL(name)
	case linux:
		switch name {
		case "ld-linux-x86-64.so.2", "libanl.so.1", "libBrokenLocale.so.1", "libc.so.6", "libdl.so.2", "libm.so.6",
			"libpthread.so.0", "libresolv.so.2", "librt.so.1", "libutil.so.1":
			return true
		}
	case darwin:
		if osplatform.DarwinSystemFramework(name) {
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

func (p platform) inspect(filename string, executable bool) (binaryInfo, error) {
	switch p {
	case windows:
		return inspectPE(filename, executable)
	case linux:
		return inspectELF(filename, executable)
	case darwin:
		return inspectMachO(filename, executable)
	default:
		return binaryInfo{}, fmt.Errorf("unknown bundle platform")
	}
}

func (p platform) validateSearch(file, app *bundledFile) error {
	for _, entry := range file.info.search {
		if _, ok := p.searchDir(entry, file, app); !ok {
			return fmt.Errorf("%s declares a loader search path outside the bundle layout: %q", file.source, entry)
		}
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

func (p platform) validateBaseline(file *bundledFile, compilerTarget string) error {
	var baseline, required, system string
	var ok bool
	switch p {
	case linux:
		_, baseline, ok = strings.Cut(compilerTarget, "-gnu.")
		required, system = file.RequiredGLIBC, "glibc"
	case darwin:
		_, baseline, ok = strings.Cut(compilerTarget, "-macos.")
		required, system = file.MinimumOS, "macOS"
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
		return fmt.Errorf("%s requires %s %s above the deployment baseline %s", file.source, system, required, baseline)
	}
	return nil
}

func (p platform) searchDir(entry string, from, app *bundledFile) (string, bool) {
	token, suffix, _ := strings.Cut(entry, "/")
	if suffix != "" && (path.IsAbs(suffix) || path.Clean(suffix) != suffix) {
		return "", false
	}
	var base string
	switch {
	case p == linux && (token == "$ORIGIN" || token == "${ORIGIN}"):
		base = path.Dir(from.Path)
	case p == darwin && token == "@loader_path":
		base = path.Dir(from.Path)
	case p == darwin && token == "@executable_path":
		base = path.Dir(app.Path)
	default:
		return "", false
	}
	dir := path.Join(base, suffix)
	return dir, dir == "." || dir == "bin" || dir == "lib"
}

func (p platform) location(dependency string, from, app *bundledFile) (name, layout string, err error) {
	if p == windows {
		if !validLeaf(dependency) {
			return "", "", fmt.Errorf("DLL import must be a file name")
		}
		return dependency, dependency, nil
	}
	if p == linux {
		if !validLeaf(dependency) {
			return "", "", fmt.Errorf("ELF dependency must be a relocatable soname")
		}
		for _, entry := range from.info.search {
			if dir, ok := p.searchDir(entry, from, app); ok && dir == "lib" {
				return dependency, path.Join(dir, dependency), nil
			}
		}
		return "", "", fmt.Errorf("ELF search path must reach the bundle lib directory for each direct dependency")
	}
	prefix, suffix, found := strings.Cut(dependency, "/")
	name = path.Base(suffix)
	if !found || !validLeaf(name) || path.IsAbs(suffix) || path.Clean(suffix) != suffix {
		return "", "", fmt.Errorf("Mach-O install name must refer to a relocatable dylib")
	}
	switch prefix {
	case "@loader_path", "@executable_path":
		dir, ok := p.searchDir(prefix+"/"+path.Dir(suffix), from, app)
		if ok {
			return name, path.Join(dir, name), nil
		}
	case "@rpath":
		if suffix != name {
			break
		}
		owners := []*bundledFile{from}
		if app != from {
			owners = append(owners, app)
		}
		for _, owner := range owners {
			for _, entry := range owner.info.search {
				if dir, ok := p.searchDir(entry, owner, app); ok && dir != "" {
					return suffix, path.Join(dir, suffix), nil
				}
			}
		}
	}
	return "", "", fmt.Errorf("Mach-O install name cannot be satisfied by the bundle layout without changing the binary")
}
