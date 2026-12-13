package model

import "fmt"

type targetDocument struct {
	Target
	RawDebugInfo    any                 `toml:"debug-info"`
	RawDependencies []any               `toml:"dependencies"`
	RawPlatform     []platformDocument  `toml:"platform"`
	LegacyConfigure *configureDocument  `toml:"configure"`
	ConfigureArray  []configureDocument `toml:"cpx-internal-configure-array"`
	RawAssets       any                 `toml:"assets"`
}

type platformDocument struct {
	Platform
	RawAssets       []any `toml:"assets"`
	RawDependencies []any `toml:"dependencies"`
}

type profileDocument struct {
	Profile
	RawDebugInfo any `toml:"debug-info"`
}

func decodeTargets(raw []targetDocument) ([]Target, error) {
	if raw == nil {
		return nil, nil
	}
	targets := make([]Target, len(raw))
	for i, doc := range raw {
		field := fmt.Sprintf("targets[%d]", i)
		target := doc.Target
		var err error
		switch assets := doc.RawAssets.(type) {
		case nil:
		case []any:
			target.Assets, err = decodeAssets(assets)
		case map[string]any:
			target.Embedded = new(EmbeddedAssets)
			err = decodeTable(assets, target.Embedded)
		default:
			err = fmt.Errorf("assets requires an array of bundle files or an embedding table")
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		target.DebugInfo, err = decodeDebugInfo(doc.RawDebugInfo)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		target.Dependencies, target.LocalDependencies, target.LocalWholeArchive, err = decodeTargetDependencies(doc.RawDependencies)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		target.Configure, err = decodeConfigure(doc.LegacyConfigure, doc.ConfigureArray)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		if doc.RawPlatform != nil {
			target.Platform = make([]Platform, len(doc.RawPlatform))
			for j, branch := range doc.RawPlatform {
				platform := branch.Platform
				platform.Assets, err = decodeAssets(branch.RawAssets)
				if err != nil {
					return nil, fmt.Errorf("%s.platform[%d]: %w", field, j, err)
				}
				platform.Dependencies, platform.LocalDependencies, platform.LocalWholeArchive, err = decodeTargetDependencies(branch.RawDependencies)
				if err != nil {
					return nil, fmt.Errorf("%s.platform[%d]: %w", field, j, err)
				}
				target.Platform[j] = platform
			}
		}
		targets[i] = target
	}
	return targets, nil
}

func decodeTargetDependencies(raw []any) ([]string, map[string]bool, map[string]bool, error) {
	if raw == nil {
		return nil, nil, nil, nil
	}
	names := make([]string, len(raw))
	var local, wholeArchive map[string]bool
	for i, item := range raw {
		switch item := item.(type) {
		case string:
			names[i] = item
		case map[string]any:
			var dep struct {
				Name         string `toml:"name"`
				Public       bool   `toml:"public"`
				WholeArchive bool   `toml:"whole-archive"`
			}
			if err := decodeTable(item, &dep); err != nil {
				return nil, nil, nil, fmt.Errorf("dependencies[%d]: %w", i, err)
			}
			names[i] = dep.Name
			if local == nil {
				local = make(map[string]bool)
			}
			local[dep.Name] = dep.Public
			if dep.WholeArchive {
				if wholeArchive == nil {
					wholeArchive = make(map[string]bool)
				}
				wholeArchive[dep.Name] = true
			}
		default:
			return nil, nil, nil, fmt.Errorf("dependencies[%d]: expected a name or a local dependency table", i)
		}
	}
	return names, local, wholeArchive, nil
}

func decodeProfiles(raw map[string]profileDocument) (map[string]Profile, error) {
	if raw == nil {
		return nil, nil
	}
	profiles := make(map[string]Profile, len(raw))
	for _, name := range sortedKeys(raw) {
		doc := raw[name]
		debug, err := decodeDebugInfo(doc.RawDebugInfo)
		if err != nil {
			return nil, fmt.Errorf("profiles.%s: %w", name, err)
		}
		profile := doc.Profile
		profile.DebugInfo = debug
		profiles[name] = profile
	}
	return profiles, nil
}

// ValidateProfilesTOML applies the project profile syntax to inline documents.
func ValidateProfilesTOML(data []byte) error {
	var doc struct {
		Profiles map[string]profileDocument `toml:"profiles"`
	}
	if err := decode(data, &doc); err != nil {
		return err
	}
	profiles, err := decodeProfiles(doc.Profiles)
	if err != nil {
		return err
	}
	return validateProfiles(profiles)
}

func decodeDebugInfo(raw any) (string, error) {
	switch value := raw.(type) {
	case nil:
		return "", nil
	case bool:
		if value {
			return "full", nil
		}
		return "none", nil
	case string:
		if value != "" {
			return value, nil
		}
	}
	return "", fmt.Errorf("debug-info must be a boolean or one of none, line-tables and full")
}
