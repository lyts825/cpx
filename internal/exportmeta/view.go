package exportmeta

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"cpx/internal/model"
	"cpx/internal/platform"

	"github.com/Masterminds/semver/v3"
)

type installView struct {
	packages []Package
	targets  map[Dependency]Target
	pcNames  map[Dependency]string
}

func newInstallView(packages []Package) (*installView, error) {
	v := &installView{
		packages: slices.Clone(packages),
		targets:  make(map[Dependency]Target),
		pcNames:  make(map[Dependency]string),
	}
	slices.SortFunc(v.packages, func(a, b Package) int { return strings.Compare(a.Name, b.Name) })
	seen := make(map[string]string)
	for i := range v.packages {
		p := &v.packages[i]
		if err := validatePackage(*p); err != nil {
			return nil, err
		}
		if p.Target != v.packages[0].Target {
			return nil, fmt.Errorf("CONFLICT: export packages use different platforms %s and %s", v.packages[0].Target, p.Target)
		}
		key := strings.ToLower(p.Name)
		if previous, ok := seen[key]; ok {
			return nil, fmt.Errorf("CONFLICT: export packages %q and %q have the same name", previous, p.Name)
		}
		seen[key] = p.Name
		p.Targets = slices.Clone(p.Targets)
		slices.SortFunc(p.Targets, func(a, b Target) int { return strings.Compare(a.Name, b.Name) })
		targetNames := make(map[string]string)
		for j := range p.Targets {
			t := &p.Targets[j]
			id := Dependency{p.Name, t.Name}
			if err := validateTarget(*t, p.Target); err != nil {
				return nil, fmt.Errorf("export %s: %w", id, err)
			}
			key := strings.ToLower(t.Name)
			if previous, ok := targetNames[key]; ok {
				return nil, fmt.Errorf("CONFLICT: export package %s contains targets %q and %q with the same name", p.Name, previous, t.Name)
			}
			targetNames[key] = t.Name
			if t.CXXStandard >= 1900 {
				t.CXXStandard %= 100
			}
			v.targets[id] = *t
			v.pcNames[id] = p.Name
			if len(p.Targets) > 1 && t.Name != p.Name {
				v.pcNames[id] += "-" + t.Name
			}
		}
	}
	if err := v.validateDependencies(); err != nil {
		return nil, err
	}
	return v, nil
}

func validatePackage(p Package) error {
	if !model.ValidName(p.Name) {
		return fmt.Errorf("invalid export package name %q", p.Name)
	}
	if _, err := semver.StrictNewVersion(p.Version); err != nil {
		return fmt.Errorf("export package %s has invalid version %q: %w", p.Name, p.Version, err)
	}
	if !model.SupportedTarget(p.Target) {
		return fmt.Errorf("export package %s has unsupported platform %q", p.Name, p.Target)
	}
	if len(p.Targets) == 0 {
		return fmt.Errorf("export package %s has no consumable target", p.Name)
	}
	if !safeText(p.Description) || strings.Contains(p.Description, "#") || !safeText(p.License) {
		return fmt.Errorf("export package %s has invalid descriptive metadata", p.Name)
	}
	return nil
}

var definitionName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validateTarget(t Target, triple string) error {
	if !model.ValidName(t.Name) {
		return fmt.Errorf("invalid target name %q", t.Name)
	}
	if !validCXXStandard(t.CXXStandard) {
		return fmt.Errorf("unsupported C++ standard %d", t.CXXStandard)
	}
	switch t.Kind {
	case "header-only":
		if t.Library != "" || t.ImportLibrary != "" {
			return fmt.Errorf("header-only targets cannot have installed libraries")
		}
	case "staticlib", "sharedlib":
		if !installPath(t.Library) {
			return fmt.Errorf("invalid prefix-relative library %q", t.Library)
		}
		needsImport := t.Kind == "sharedlib" && triple == model.WindowsTarget
		if needsImport && (!installPath(t.ImportLibrary) || t.ImportLibrary == t.Library) {
			return fmt.Errorf("Windows shared target needs a distinct, prefix-relative import library")
		}
		if !needsImport && t.ImportLibrary != "" {
			return fmt.Errorf("only Windows shared targets have a separate import library")
		}
	default:
		return fmt.Errorf("unsupported target kind %q", t.Kind)
	}
	for _, dir := range t.IncludeDirs {
		if !installPath(dir) {
			return fmt.Errorf("invalid prefix-relative include directory %q", dir)
		}
	}
	definitions := make(map[string]string)
	for _, definition := range t.Defines {
		name, _, _ := strings.Cut(definition, "=")
		if !definitionName.MatchString(name) || !safeText(definition) || strings.ContainsAny(definition, ";#[]^`") || strings.HasSuffix(definition, "\\") {
			return fmt.Errorf("cannot represent compile definition %q in consumer metadata", definition)
		}
		if previous, ok := definitions[name]; ok && previous != definition {
			return fmt.Errorf("CONFLICT: compile definitions %q and %q assign the same macro", previous, definition)
		}
		definitions[name] = definition
	}
	for _, lib := range t.SystemLibraries {
		name, framework, ok := platform.ParseSystemLibrary(lib)
		if !ok || framework || name != lib {
			return fmt.Errorf("invalid system library name %q", lib)
		}
	}
	for _, name := range t.Frameworks {
		_, _, ok := platform.ParseSystemLibrary("framework:" + name)
		if !ok || triple != model.MacOSTarget {
			return fmt.Errorf("invalid Darwin framework %q for %s", name, triple)
		}
	}
	return nil
}

func validCXXStandard(standard int) bool {
	switch standard {
	case 0, 98, 1998, 3, 2003, 11, 2011, 14, 2014, 17, 2017, 20, 2020, 23, 2023, 26, 2026:
		return true
	default:
		return false
	}
}

// CMake groups C++98 and C++03 under the same feature level.
func cmakeStandard(t Target) int {
	if t.CXXStandard == 3 {
		return 98
	}
	return t.CXXStandard
}

func installPath(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, `\:;"#[]`) && safeText(name)
}

func safeText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl) &&
		!strings.Contains(s, "${") && !strings.Contains(s, "$<")
}

func (v *installView) validateDependencies() error {
	state := make(map[Dependency]uint8)
	var visit func(Dependency) error
	visit = func(id Dependency) error {
		switch state[id] {
		case 1:
			return fmt.Errorf("CONFLICT: export dependency cycle through %s", id)
		case 2:
			return nil
		}
		state[id] = 1
		t := v.targets[id]
		for _, dep := range append(slices.Clone(t.Public), t.Private...) {
			if _, ok := v.targets[dep]; !ok {
				return fmt.Errorf("export %s requires missing installed target %s", id, dep)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[id] = 2
		return nil
	}
	for _, p := range v.packages {
		for _, t := range p.Targets {
			if err := visit(Dependency{p.Name, t.Name}); err != nil {
				return err
			}
		}
	}
	return nil
}

func linkOnly(t Target) []Dependency {
	if t.Kind != "staticlib" {
		return nil
	}
	var deps []Dependency
	for _, dep := range t.Private {
		if !slices.Contains(t.Public, dep) {
			deps = append(deps, dep)
		}
	}
	return deps
}

func linkerFile(t Target) string {
	if t.ImportLibrary != "" {
		return t.ImportLibrary
	}
	return t.Library
}
