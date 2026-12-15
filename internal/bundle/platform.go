package bundle

import (
	"fmt"
	"path"
	"strings"

	"cpx/internal/bininspect"
	osplatform "cpx/internal/platform"
)

type platform int

const (
	unknown platform = iota
	windows
	linux
	wasi
)

func platformFor(target string) (platform, error) {
	switch target {
	case osplatform.WindowsTarget, osplatform.MSVCTarget:
		return windows, nil
	case osplatform.LinuxTarget:
		return linux, nil
	case osplatform.WASITarget, osplatform.WASIThreadsTarget:
		return wasi, nil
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

func (p platform) target() string {
	switch p {
	case windows:
		return osplatform.WindowsTarget
	case linux:
		return osplatform.LinuxTarget
	case wasi:
		return osplatform.WASITarget
	default:
		return ""
	}
}

func (p platform) isSystem(name string) bool {
	return bininspect.SystemImport(p.target(), name)
}

func (p platform) inspect(filename string, executable bool) (binaryInfo, error) {
	info, err := bininspect.Inspect(p.target(), filename, executable)
	return binaryInfo{imports: info.Imports, search: info.Search, identity: info.Identity,
		glibc: info.GLIBC, signature: info.Signature}, err
}

func (p platform) validateSearch(file *bundledFile) error {
	for _, entry := range file.info.search {
		if _, ok := p.searchDir(entry, file); !ok {
			return fmt.Errorf("%s declares a loader search path outside the bundle layout: %q", file.source, entry)
		}
	}
	return nil
}

func (p platform) validateBaseline(file *bundledFile, compilerTarget string) error {
	return bininspect.ValidateBaseline(p.target(), compilerTarget, file.source,
		bininspect.Image{GLIBC: file.RequiredGLIBC})
}

func (p platform) searchDir(entry string, from *bundledFile) (string, bool) {
	token, suffix, _ := strings.Cut(entry, "/")
	if suffix != "" && (path.IsAbs(suffix) || path.Clean(suffix) != suffix) {
		return "", false
	}
	if p != linux || (token != "$ORIGIN" && token != "${ORIGIN}") {
		return "", false
	}
	dir := path.Join(path.Dir(from.Path), suffix)
	return dir, dir == "." || dir == "bin" || dir == "lib"
}

func (p platform) location(dependency string, from *bundledFile) (name, layout string, err error) {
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
			if dir, ok := p.searchDir(entry, from); ok && dir == "lib" {
				return dependency, path.Join(dir, dependency), nil
			}
		}
		return "", "", fmt.Errorf("ELF search path must reach the bundle lib directory for each direct dependency")
	}
	return "", "", fmt.Errorf("unsupported bundle platform")
}
