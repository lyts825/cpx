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
	darwin
)

func platformFor(target string) (platform, error) {
	switch target {
	case osplatform.WindowsTarget, osplatform.MSVCTarget:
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

func (p platform) target() string {
	switch p {
	case windows:
		return osplatform.WindowsTarget
	case linux:
		return osplatform.LinuxTarget
	case darwin:
		return osplatform.MacOSTarget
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
		minimumOS: info.MinimumOS, glibc: info.GLIBC, signature: info.Signature}, err
}

func (p platform) validateSearch(file, app *bundledFile) error {
	for _, entry := range file.info.search {
		if _, ok := p.searchDir(entry, file, app); !ok {
			return fmt.Errorf("%s declares a loader search path outside the bundle layout: %q", file.source, entry)
		}
	}
	return nil
}

func (p platform) validateBaseline(file *bundledFile, compilerTarget string) error {
	return bininspect.ValidateBaseline(p.target(), compilerTarget, file.source,
		bininspect.Image{GLIBC: file.RequiredGLIBC, MinimumOS: file.MinimumOS})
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
