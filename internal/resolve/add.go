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

func splitDependencySpec(spec string) (name, rangeText string, versioned bool) {
	if n, r, ok := strings.Cut(spec, "@"); ok {
		return n, r, true
	}
	for i := 0; i < len(spec); i++ {
		switch spec[i] {
		case '>', '<', '=', '^', '~', '!':
			r := spec[i:]
			if strings.HasPrefix(r, "==") {
				r = "=" + strings.TrimPrefix(r, "==")
			} else if strings.HasPrefix(r, "~=") {
				r = "~" + strings.TrimPrefix(r, "~=")
			}
			return spec[:i], r, true
		}
	}
	return spec, "", false
}

func parseDependencySpec(spec, path string) (dependencySpec, error) {
	name, rangeText, versioned := splitDependencySpec(spec)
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

func formatTOMLKey(name string) string {
	if len(name) == 0 {
		return strconv.Quote(name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return strconv.Quote(name)
		}
	}
	return name
}

func nodeEndOffset(node *unstable.Node) int {
	end := int(node.Raw.Offset) + int(node.Raw.Length)
	children := node.Children()
	for children.Next() {
		if childEnd := nodeEndOffset(children.Node()); childEnd > end {
			end = childEnd
		}
	}
	return end
}

func lineEndOffset(data []byte, offset int) int {
	if offset < 0 {
		offset = 0
	}
	if offset > len(data) {
		return len(data)
	}
	if idx := bytes.IndexByte(data[offset:], '\n'); idx >= 0 {
		return offset + idx + 1
	}
	return len(data)
}

func formatInlineDependencyLine(dep dependencyEntry, nl string) string {
	return formatTOMLKey(dep.name) + " = { " + strings.Join(dependencyFields(dep.value), ", ") + " }" + nl
}

func insertManifestDependencies(data []byte, field string, dependencies []dependencyEntry) ([]byte, error) {
	nl := manifestNewline(data)
	var parser unstable.Parser
	parser.Reset(data)
	inRoot := true
	inTargetTable := false
	foundTargetTable := false
	tableInsertAt := -1
	dottedInsertAt := -1
	for parser.NextExpression() {
		node := parser.Expression()
		switch node.Kind {
		case unstable.Table, unstable.ArrayTable:
			inRoot = false
			if inTargetTable {
				inTargetTable = false
			}
			if node.Kind == unstable.Table {
				keys := tomlKeys(node)
				if len(keys) == 1 && keys[0] == field {
					inTargetTable = true
					foundTargetTable = true
					tableInsertAt = lineEndOffset(data, nodeEndOffset(node))
				}
			}
		case unstable.KeyValue:
			if inRoot {
				keys := tomlKeys(node)
				if len(keys) == 1 && keys[0] == field {
					table := node.Value()
					if table.Kind != unstable.InlineTable {
						return nil, fmt.Errorf("MANIFEST_INVALID: %s must be a TOML table", field)
					}
					at := int(table.Raw.Offset) + 1
					entries := make([]string, 0, len(dependencies))
					for _, dependency := range dependencies {
						entry := strings.Join(dependencyFields(dependency.value), ", ")
						entries = append(entries, formatTOMLKey(dependency.name)+" = { "+entry+" }")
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
				if len(keys) >= 2 && keys[0] == field {
					dottedInsertAt = lineEndOffset(data, nodeEndOffset(node.Value()))
				}
			}
			if inTargetTable {
				tableInsertAt = lineEndOffset(data, nodeEndOffset(node.Value()))
			}
		}
	}
	if err := parser.Error(); err != nil {
		return nil, err
	}
	if foundTargetTable && tableInsertAt >= 0 {
		var insertion bytes.Buffer
		if tableInsertAt > 0 && data[tableInsertAt-1] != '\n' {
			insertion.WriteString(nl)
		}
		for _, dependency := range dependencies {
			insertion.WriteString(formatInlineDependencyLine(dependency, nl))
		}
		out := make([]byte, 0, len(data)+insertion.Len())
		out = append(out, data[:tableInsertAt]...)
		out = append(out, insertion.Bytes()...)
		out = append(out, data[tableInsertAt:]...)
		return out, nil
	}
	if dottedInsertAt >= 0 {
		var insertion bytes.Buffer
		if dottedInsertAt > 0 && data[dottedInsertAt-1] != '\n' {
			insertion.WriteString(nl)
		}
		for _, dependency := range dependencies {
			insertion.WriteString(field + "." + formatInlineDependencyLine(dependency, nl))
		}
		out := make([]byte, 0, len(data)+insertion.Len())
		out = append(out, data[:dottedInsertAt]...)
		out = append(out, insertion.Bytes()...)
		out = append(out, data[dottedInsertAt:]...)
		return out, nil
	}
	var result bytes.Buffer
	result.Write(data)
	if len(data) != 0 && data[len(data)-1] != '\n' {
		result.WriteString(nl)
	}
	if len(data) != 0 {
		result.WriteString(nl)
	}
	result.WriteString("[" + field + "]" + nl)
	for _, dependency := range dependencies {
		result.WriteString(formatInlineDependencyLine(dependency, nl))
	}
	return result.Bytes(), nil
}

func manifestNewline(data []byte) string {
	if bytes.Contains(data, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}
