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
}

func addToManifest(data []byte, store *registry.Store, spec string) ([]byte, error) {
	return addManifestDependencies(data, store, []string{spec}, DependencyOptions{})
}

type dependencySpec struct {
	name, source, version string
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
	return dependencySpec{name: name, source: source, version: rangeText}, nil
}

func addManifestDependencies(data []byte, store *registry.Store, specs []string, opt DependencyOptions) ([]byte, error) {
	dependencies := make([]dependencySpec, 0, len(specs))
	requested := make(map[string]bool, len(specs))
	for _, spec := range specs {
		dep, err := parseDependencySpec(spec, opt.Path)
		if err != nil {
			return nil, err
		}
		name := strings.ToLower(dep.name)
		if requested[name] {
			return nil, fmt.Errorf("USAGE: dependency %q is requested more than once", dep.name)
		}
		requested[name] = true
		dependencies = append(dependencies, dep)
	}
	m, err := model.ParseManifest(data)
	if err != nil {
		return nil, err
	}
	if m.Package.Name == "" {
		return nil, fmt.Errorf("MANIFEST_INVALID: cpx add requires a package in the workspace root")
	}
	declared := declaredDependencyNames(m)
	for _, dependency := range dependencies {
		if existing := declared[strings.ToLower(dependency.name)]; existing != "" {
			return nil, fmt.Errorf("MANIFEST_INVALID: dependency %q already exists in cpx.toml", existing)
		}
	}
	var fallbackSource string
	for i, dependency := range dependencies {
		if opt.Path != "" || dependency.source != "" {
			continue
		}
		if fallbackSource == "" {
			fallbackSource, err = defaultSource(store)
			if err != nil {
				return nil, err
			}
		}
		dependencies[i].source = fallbackSource
	}
	common, err := dependencyOptionFields(opt)
	if err != nil {
		return nil, err
	}
	return insertManifestDependencies(data, dependencies, opt.Path, common)
}

func dependencyOptionFields(opt DependencyOptions) ([]string, error) {
	var fields []string
	if opt.Public {
		fields = append(fields, "public = true")
	}
	if opt.Optional {
		fields = append(fields, "optional = true")
	}
	if len(opt.Features) != 0 {
		features := make([]string, len(opt.Features))
		for i, feature := range opt.Features {
			if !model.ValidName(feature) {
				return nil, fmt.Errorf("USAGE: invalid dependency feature %q", feature)
			}
			features[i] = strconv.Quote(feature)
		}
		fields = append(fields, "features = ["+strings.Join(features, ", ")+"]")
	}
	return fields, nil
}

func (d dependencySpec) fields(path string, common []string) []string {
	var fields []string
	if path != "" {
		fields = append(fields, "path = "+strconv.Quote(filepath.ToSlash(path)))
	} else {
		fields = append(fields, "registry = "+strconv.Quote(d.source))
	}
	if d.version != "" {
		fields = append(fields, "version = "+strconv.Quote(d.version))
	}
	return append(fields, common...)
}

func insertManifestDependencies(data []byte, dependencies []dependencySpec, path string, common []string) ([]byte, error) {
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
		if !keys.Next() || string(keys.Node().Data) != "dependencies" || keys.Next() {
			continue
		}
		table := node.Value()
		if table.Kind != unstable.InlineTable {
			return nil, fmt.Errorf("MANIFEST_INVALID: dependencies must be a TOML table")
		}
		at := int(table.Raw.Offset) + 1
		entries := make([]string, 0, len(dependencies))
		for _, dependency := range dependencies {
			entry := strings.Join(dependency.fields(path, common), ", ")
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
		result.WriteString(nl + "[dependencies." + strconv.Quote(dependency.name) + "]" + nl)
		for _, field := range dependency.fields(path, common) {
			result.WriteString(field + nl)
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
