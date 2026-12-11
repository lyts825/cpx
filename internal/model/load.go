package model

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

func LoadManifest(dir string) (*Manifest, error) {
	return load(filepath.Join(dir, "cpx.toml"), ParseManifest)
}

func LoadPort(dir string) (*Manifest, error) {
	return load(filepath.Join(dir, "port.toml"), ParsePort)
}

func load(file string, parse func([]byte) (*Manifest, error)) (*Manifest, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	m, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return m, nil
}

func ParseManifest(data []byte) (*Manifest, error) {
	return parse(data, false)
}

func ParsePort(data []byte) (*Manifest, error) {
	return parse(data, true)
}

type workspaceDocument struct {
	Workspace
	RawDependencies map[string]any `toml:"dependencies"`
}

func parse(data []byte, port bool) (*Manifest, error) {
	data, err := normalizeConfigureTables(data)
	if err != nil {
		return nil, err
	}
	// Decode the mixed-form fields separately. The remaining fields use the
	// strict typed decoder directly.
	var doc struct {
		Manifest
		RawSource            sourceDocument             `toml:"source"`
		RawDependencies      map[string]any             `toml:"dependencies"`
		RawDevDependencies   map[string]any             `toml:"dev-dependencies"`
		RawBuildDependencies map[string]any             `toml:"build-dependencies"`
		RawWorkspace         workspaceDocument          `toml:"workspace"`
		RawOverrides         map[string]any             `toml:"overrides"`
		RawTargets           []targetDocument           `toml:"targets"`
		RawProfiles          map[string]profileDocument `toml:"profiles"`
	}
	if err := decode(data, &doc); err != nil {
		return nil, err
	}
	m := &doc.Manifest
	m.Source, err = doc.RawSource.source()
	if err != nil {
		return nil, err
	}
	m.Workspace = doc.RawWorkspace.Workspace
	m.Dependencies, err = decodeDependencies("dependencies", doc.RawDependencies)
	if err != nil {
		return nil, err
	}
	m.DevDependencies, err = decodeDependencies("dev-dependencies", doc.RawDevDependencies)
	if err != nil {
		return nil, err
	}
	m.Workspace.Dependencies, err = decodeDependencies("workspace.dependencies", doc.RawWorkspace.RawDependencies)
	if err != nil {
		return nil, err
	}
	m.BuildDependencies, err = decodeDependencies("build-dependencies", doc.RawBuildDependencies)
	if err != nil {
		return nil, err
	}
	m.Overrides, err = decodeDependencies("overrides", doc.RawOverrides)
	if err != nil {
		return nil, err
	}
	m.Targets, err = decodeTargets(doc.RawTargets)
	if err != nil {
		return nil, err
	}
	m.Profiles, err = decodeProfiles(doc.RawProfiles)
	if err != nil {
		return nil, err
	}
	if err := validate(m, port); err != nil {
		return nil, err
	}
	return m, nil
}

func decode(data []byte, out any) error {
	err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(out)
	var unknown *toml.StrictMissingError
	if errors.As(err, &unknown) {
		fields := make([]string, 0, len(unknown.Errors))
		for _, issue := range unknown.Errors {
			key := issue.Key()
			if len(key) > 1 && key[0] == "targets" && key[1] == configureArrayField {
				key[1] = "configure"
			}
			fields = append(fields, fmt.Sprintf("%q", strings.Join(key, ".")))
		}
		return fmt.Errorf("unsupported TOML field(s): %s", strings.Join(fields, ", "))
	}
	var invalid *toml.DecodeError
	if errors.As(err, &invalid) {
		line, column := invalid.Position()
		return fmt.Errorf("line %d, column %d: %w", line, column, err)
	}
	return err
}

func decodeTable(fields map[string]any, out any) error {
	data, err := toml.Marshal(fields)
	if err != nil {
		return err
	}
	return decode(data, out)
}

// DecodeDependencyTable reads the project forms of a dependencies table.
func DecodeDependencyTable(raw map[string]any) (map[string]Dependency, error) {
	return decodeDependencies("dependencies", raw)
}

func decodeDependencies(field string, raw map[string]any) (map[string]Dependency, error) {
	if raw == nil {
		return nil, nil
	}
	deps := make(map[string]Dependency, len(raw))
	for _, name := range sortedKeys(raw) {
		var dep Dependency
		switch value := raw[name].(type) {
		case string:
			if value == "" {
				return nil, fmt.Errorf("%s.%s: version must not be empty", field, name)
			}
			dep.Version = value
		case map[string]any:
			if err := decodeTable(value, &dep); err != nil {
				return nil, fmt.Errorf("%s.%s: %w", field, name, err)
			}
		default:
			return nil, fmt.Errorf("%s.%s: wanted a version string or dependency table", field, name)
		}
		dep.SHA256 = strings.ToLower(dep.SHA256)
		slices.Sort(dep.Components)
		deps[name] = dep
	}
	return deps, nil
}
