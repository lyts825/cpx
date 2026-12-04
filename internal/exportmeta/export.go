// Package exportmeta writes consumer metadata for a resolved installation.
package exportmeta

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type Format string

const (
	CMake     Format = "cmake"
	CPS       Format = "cps"
	PkgConfig Format = "pkgconfig"
)

// ParseFormats parses comma-separated format names. An empty value selects all.
func ParseFormats(csv string) ([]Format, error) {
	if strings.TrimSpace(csv) == "" {
		return []Format{CMake, CPS, PkgConfig}, nil
	}
	var formats []Format
	for name := range strings.SplitSeq(csv, ",") {
		name = strings.TrimSpace(name)
		if name == "pkg-config" {
			name = string(PkgConfig)
		}
		formats = append(formats, Format(name))
	}
	if err := validateFormats(formats); err != nil {
		return nil, err
	}
	return formats, nil
}

func validateFormats(formats []Format) error {
	seen := make(map[Format]bool)
	for _, f := range formats {
		switch f {
		case CMake, CPS, PkgConfig:
		default:
			return fmt.Errorf("unknown export format %q (expected cmake, cps or pkgconfig)", f)
		}
		if seen[f] {
			return fmt.Errorf("duplicate export format %q", f)
		}
		seen[f] = true
	}
	return nil
}

type Package struct {
	Name, Version, Description, License string
	Target                              string
	Targets                             []Target
}

type Target struct {
	Name, Kind, Library, ImportLibrary                string
	IncludeDirs, Defines, SystemLibraries, Frameworks []string
	Public, Private                                   []Dependency
	CXX                                               bool
	CXXStandard                                       int
}

type Dependency struct {
	Package, Target string
}

func (d Dependency) String() string { return d.Package + "::" + d.Target }

type output struct {
	path string
	data []byte
}

// Write renders an already verified installation. Library, ImportLibrary and
// IncludeDirs are slash-delimited paths relative to prefix. The caller owns
// the installation transaction and supplies a private staging directory.
func Write(prefix string, packages []Package, formats []Format) error {
	if len(formats) == 0 || len(packages) == 0 {
		return validateFormats(formats)
	}
	outputs, err := render(packages, formats)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(prefix)
	if err != nil {
		return err
	}
	defer root.Close()
	var pending []output
	for _, file := range outputs {
		exists, err := checkOutput(root, file)
		if err != nil {
			return err
		}
		if !exists {
			pending = append(pending, file)
		}
	}
	for _, file := range pending {
		if err := writeNew(root, file); err != nil {
			return err
		}
	}
	return nil
}

func render(packages []Package, formats []Format) ([]output, error) {
	if err := validateFormats(formats); err != nil {
		return nil, err
	}
	view, err := newInstallView(packages)
	if err != nil {
		return nil, err
	}
	var files []output
	seen := make(map[string]string)
	for _, p := range view.packages {
		for _, f := range formats {
			var generated []output
			switch f {
			case CMake:
				generated = cmakeFiles(p)
			case CPS:
				file, err := cpsFile(p)
				if err != nil {
					return nil, err
				}
				generated = []output{file}
			case PkgConfig:
				generated = pkgConfigFiles(view, p)
			}
			for _, file := range generated {
				key := strings.ToLower(file.path)
				if previous, ok := seen[key]; ok {
					return nil, fmt.Errorf("CONFLICT: export paths %q and %q collide", previous, file.path)
				}
				seen[key] = file.path
				files = append(files, file)
			}
		}
	}
	slices.SortFunc(files, func(a, b output) int { return strings.Compare(a.path, b.path) })
	return files, nil
}

func checkOutput(root *os.Root, file output) (bool, error) {
	for dir := path.Dir(file.path); dir != "."; dir = path.Dir(dir) {
		info, err := root.Lstat(filepath.FromSlash(dir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !info.IsDir() {
			return false, fmt.Errorf("CONFLICT: export parent %q is not a directory", dir)
		}
	}
	name := filepath.FromSlash(file.path)
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode().IsRegular() && info.Size() == int64(len(file.data)) {
		data, err := root.ReadFile(name)
		if err != nil {
			return false, err
		}
		if bytes.Equal(data, file.data) {
			return true, nil
		}
	}
	return false, fmt.Errorf("CONFLICT: export file %q already exists with different contents or type", file.path)
}

func writeNew(root *os.Root, file output) error {
	name := filepath.FromSlash(file.path)
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	stream, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("CONFLICT: export file %q appeared while staging", file.path)
	}
	if err != nil {
		return err
	}
	_, err = stream.Write(file.data)
	return errors.Join(err, stream.Close())
}
