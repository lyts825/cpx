package resolve

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"cpx/internal/model"
	"cpx/internal/registry"
	"github.com/Masterminds/semver/v3"
	"github.com/pelletier/go-toml/v2/unstable"
)

type DependencyOptions struct {
	Package, Path    string
	Public, Optional bool
	Features         []string
	Dev, Update      bool
}

func addToManifest(data []byte, store *registry.Store, spec string) ([]byte, error) {
	return addManifestDependencies(data, store, []string{spec}, DependencyOptions{})
}

type dependencySpec struct {
	name, source, version string
	versioned             bool
}

func parseDependencySpec(spec, path string) (dependencySpec, error) {
	name, rangeText, versioned := strings.Cut(spec, "@")
	source, packageText, qualified := strings.Cut(name, "/")
	if qualified {
		name = packageText
	} else {
		source = ""
	}
	if !model.ValidName(name) || qualified && !model.ValidName(source) {
		return dependencySpec{}, fmt.Errorf("MANIFEST_INVALID: invalid package specification %q; expected [registry/]pkg[@constraint]", spec)
	}
	if !versioned && path == "" {
		rangeText = "*"
	}
	if versioned {
		if _, err := semver.NewConstraint(rangeText); err != nil || rangeText == "" {
			return dependencySpec{}, fmt.Errorf("MANIFEST_INVALID: invalid version constraint %q", rangeText)
		}
	}
	if path != "" && qualified {
		return dependencySpec{}, fmt.Errorf("USAGE: --path cannot be combined with a registry-qualified dependency")
	}
	return dependencySpec{name: name, source: source, version: rangeText, versioned: versioned}, nil
}

func addManifestDependencies(data []byte, store *registry.Store, specs []string, opt DependencyOptions) ([]byte, error) {
	result, _, err := prepareDependencyAdd(data, store, specs, opt, nil)
	return result, err
}

type dependencyEntry struct {
	name  string
	value model.Dependency
}

func prepareDependencyAdd(data []byte, store *registry.Store, specs []string, opt DependencyOptions, overrides map[string]model.Dependency) ([]byte, map[string]bool, error) {
	if opt.Dev && opt.Public {
		return nil, nil, fmt.Errorf("USAGE: --dev dependencies are private")
	}
	for _, feature := range opt.Features {
		if !model.ValidName(feature) {
			return nil, nil, fmt.Errorf("USAGE: invalid dependency feature %q", feature)
		}
	}
	dependencies := make([]dependencySpec, 0, len(specs))
	requested := make(map[string]bool, len(specs))
	for _, spec := range specs {
		dep, err := parseDependencySpec(spec, opt.Path)
		if err != nil {
			return nil, nil, err
		}
		name := strings.ToLower(dep.name)
		if requested[name] {
			return nil, nil, fmt.Errorf("USAGE: dependency %q is requested more than once", dep.name)
		}
		requested[name] = true
		dependencies = append(dependencies, dep)
	}
	m, err := model.ParseManifest(data)
	if err != nil {
		return nil, nil, err
	}
	if m.Package.Name == "" {
		return nil, nil, fmt.Errorf("MANIFEST_INVALID: cpx add requires a named package")
	}
	group := dependencyGroup(m, opt.Dev)
	field := dependencyTable(opt.Dev)
	declared := declaredDependencyNames(group)
	replace := make(map[string]bool)
	automatic := make(map[string]bool)
	entries := make([]dependencyEntry, 0, len(dependencies))
	var fallbackSource string
	for _, dependency := range dependencies {
		name := dependency.name
		value := model.Dependency{Registry: dependency.source, Version: dependency.version, Path: opt.Path}
		existing := declared[strings.ToLower(name)]
		if opt.Update && existing == "" {
			return nil, nil, fmt.Errorf("MANIFEST_INVALID: dependency %q is not declared in [%s]", name, field)
		}
		if existing != "" {
			if !opt.Update {
				return nil, nil, fmt.Errorf("MANIFEST_INVALID: dependency %q already exists in cpx.toml; use cpx add --update to edit it", existing)
			}
			name = existing
			replace[name] = true
			value, err = updateDependency(group[name], dependency, opt)
			if err != nil {
				return nil, nil, err
			}
		}
		override := overrides[name]
		if existing == "" && value.Registry == "" && value.Path == "" && override.Registry == "" && override.Path == "" {
			if fallbackSource == "" {
				fallbackSource, err = defaultSource(store)
				if err != nil {
					return nil, nil, err
				}
			}
			value.Registry = fallbackSource
		}
		if existing == "" && value.Path == "" && !dependency.versioned {
			automatic[name] = true
		}
		if opt.Features != nil {
			value.Features = opt.Features
		}
		value.Public = value.Public || opt.Public
		value.Optional = value.Optional || opt.Optional
		entries = append(entries, dependencyEntry{name, value})
	}
	if len(replace) != 0 {
		data, err = removeDependencyDeclarations(data, field, replace)
		if err != nil {
			return nil, nil, err
		}
	}
	result, err := insertManifestDependencies(data, field, entries)
	return result, automatic, err
}

func updateDependency(value model.Dependency, requested dependencySpec, opt DependencyOptions) (model.Dependency, error) {
	if value.Workspace && (requested.versioned || requested.source != "" || opt.Path != "") {
		return value, fmt.Errorf("USAGE: dependency %q inherits its source and constraint from [workspace.dependencies]", requested.name)
	}
	if requested.source != "" {
		value.Registry, value.Path = requested.source, ""
		value.Prefix = ""
		value.URL, value.SHA256, value.Port = "", "", ""
	}
	if opt.Path != "" {
		value.Registry, value.Path = "", opt.Path
		value.Prefix = ""
		value.URL, value.SHA256, value.Port = "", "", ""
	}
	if requested.versioned {
		value.Version = requested.version
	}
	return value, nil
}

func dependencyFields(dep model.Dependency) []string {
	var fields []string
	if dep.Workspace {
		fields = append(fields, "workspace = true")
	}
	if dep.Path != "" {
		fields = append(fields, "path = "+strconv.Quote(filepath.ToSlash(dep.Path)))
	}
	if dep.Prefix != "" {
		fields = append(fields, "prefix = "+strconv.Quote(filepath.ToSlash(dep.Prefix)))
	}
	if dep.URL != "" {
		fields = append(fields, "url = "+strconv.Quote(dep.URL), "sha256 = "+strconv.Quote(dep.SHA256))
		if dep.Port != "" {
			fields = append(fields, "port = "+strconv.Quote(dep.Port))
		}
	}
	if dep.Registry != "" {
		fields = append(fields, "registry = "+strconv.Quote(dep.Registry))
	}
	if dep.Version != "" {
		fields = append(fields, "version = "+strconv.Quote(dep.Version))
	}
	if dep.Public {
		fields = append(fields, "public = true")
	}
	if dep.Optional {
		fields = append(fields, "optional = true")
	}
	if dep.WholeArchive {
		fields = append(fields, "whole-archive = true")
	}
	if dep.Features != nil {
		features := make([]string, len(dep.Features))
		for i, feature := range dep.Features {
			features[i] = strconv.Quote(feature)
		}
		fields = append(fields, "features = ["+strings.Join(features, ", ")+"]")
	}
	if len(dep.Components) != 0 {
		components := make([]string, len(dep.Components))
		for i, component := range dep.Components {
			components[i] = strconv.Quote(component)
		}
		fields = append(fields, "components = ["+strings.Join(components, ", ")+"]")
	}
	if dep.When != nil {
		conditions := make([]string, 0, len(dep.When))
		for _, key := range sortedKeys(dep.When) {
			conditions = append(conditions, strconv.Quote(key)+" = "+strconv.Quote(dep.When[key]))
		}
		fields = append(fields, "when = { "+strings.Join(conditions, ", ")+" }")
	}
	return fields
}

func insertManifestDependencies(data []byte, field string, dependencies []dependencyEntry) ([]byte, error) {
	var parser unstable.Parser
	parser.Reset(data)
	for parser.NextExpression() {
		node := parser.Expression()
		if node.Kind == unstable.Table || node.Kind == unstable.ArrayTable {
			break
		}
		if node.Kind != unstable.KeyValue {
			continue
		}
		keys := node.Key()
		if !keys.Next() || string(keys.Node().Data) != field || keys.Next() {
			continue
		}
		table := node.Value()
		if table.Kind != unstable.InlineTable {
			return nil, fmt.Errorf("MANIFEST_INVALID: %s must be a TOML table", field)
		}
		at := int(table.Raw.Offset) + 1
		entries := make([]string, 0, len(dependencies))
		for _, dependency := range dependencies {
			entry := strings.Join(dependencyFields(dependency.value), ", ")
			entries = append(entries, strconv.Quote(dependency.name)+" = { "+entry+" }")
		}
		insert := " " + strings.Join(entries, ", ")
		if table.Child() != nil {
			insert += ","
		} else {
			insert += " "
		}
		out := make([]byte, 0, len(data)+len(insert))
		out = append(out, data[:at]...)
		out = append(out, insert...)
		out = append(out, data[at:]...)
		return out, nil
	}
	if err := parser.Error(); err != nil {
		return nil, err
	}
	nl := manifestNewline(data)
	var result bytes.Buffer
	result.Write(data)
	if len(data) != 0 && data[len(data)-1] != '\n' {
		result.WriteString(nl)
	}
	for _, dependency := range dependencies {
		result.WriteString(nl + "[" + field + "." + strconv.Quote(dependency.name) + "]" + nl)
		for _, assignment := range dependencyFields(dependency.value) {
			result.WriteString(assignment + nl)
		}
	}
	return result.Bytes(), nil
}

func manifestNewline(data []byte) string {
	if bytes.Contains(data, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}
