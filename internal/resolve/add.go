package resolve

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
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
	return addManifestDependency(data, store, spec, DependencyOptions{})
}

func addManifestDependency(data []byte, store *registry.Store, spec string, opt DependencyOptions) ([]byte, error) {
	name, rangeText, versioned := strings.Cut(spec, "@")
	source, packageText, qualified := strings.Cut(name, "/")
	if qualified {
		name = packageText
	} else {
		source = ""
	}
	if !model.ValidName(name) || qualified && !model.ValidName(source) {
		return nil, fmt.Errorf("MANIFEST_INVALID: invalid package specification %q; expected [registry/]pkg[@constraint]", spec)
	}
	if !versioned && opt.Path == "" {
		rangeText = "*"
	}
	if versioned {
		if _, err := semver.NewConstraint(rangeText); err != nil || rangeText == "" {
			return nil, fmt.Errorf("MANIFEST_INVALID: invalid version constraint %q", rangeText)
		}
	}
	m, err := model.ParseManifest(data)
	if err != nil {
		return nil, err
	}
	if m.Package.Name == "" {
		return nil, fmt.Errorf("MANIFEST_INVALID: cpx add requires a package in the workspace root")
	}
	for existing := range m.Dependencies {
		if strings.EqualFold(existing, name) {
			return nil, fmt.Errorf("MANIFEST_INVALID: dependency %q already exists in cpx.toml", existing)
		}
	}
	var fields []string
	if opt.Path != "" {
		if qualified {
			return nil, fmt.Errorf("USAGE: --path cannot be combined with a registry-qualified dependency")
		}
		fields = append(fields, "path = "+strconv.Quote(filepath.ToSlash(opt.Path)))
	} else {
		if !qualified {
			source, err = defaultSource(store)
			if err != nil {
				return nil, err
			}
		}
		fields = append(fields, "registry = "+strconv.Quote(source))
	}
	if rangeText != "" {
		fields = append(fields, "version = "+strconv.Quote(rangeText))
	}
	if opt.Public {
		fields = append(fields, "public = true")
	}
	if opt.Optional {
		fields = append(fields, "optional = true")
	}
	if len(opt.Features) != 0 {
		features := slices.Clone(opt.Features)
		for i, feature := range features {
			if !model.ValidName(feature) {
				return nil, fmt.Errorf("USAGE: invalid dependency feature %q", feature)
			}
			features[i] = strconv.Quote(feature)
		}
		fields = append(fields, "features = ["+strings.Join(features, ", ")+"]")
	}
	entry := strings.Join(fields, ", ")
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
		insert := " " + strconv.Quote(name) + " = { " + entry + " }"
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
	result.WriteString(nl + "[dependencies." + strconv.Quote(name) + "]" + nl)
	for _, field := range fields {
		result.WriteString(field + nl)
	}
	return result.Bytes(), nil
}

func manifestNewline(data []byte) string {
	if bytes.Contains(data, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}
