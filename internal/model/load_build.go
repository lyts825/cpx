package model

import "fmt"

// targetDocument 只暂存有多种合法写法的字段，其余字段由嵌入的 Target 直接解码。
type targetDocument struct {
	Target
	RawDebugInfo    any                 `toml:"debug-info"`
	RawDependencies []any               `toml:"dependencies"`
	RawPlatform     []platformDocument  `toml:"platform"`
	LegacyConfigure *configureDocument  `toml:"configure"`
	ConfigureArray  []configureDocument `toml:"cpx-internal-configure-array"`
	RawAssets       any                 `toml:"assets"`
}

// platformDocument 记录条件分支的资源列表和依赖。分支只能追加分发文件，
// 嵌入表由目标主体声明。
type platformDocument struct {
	Platform
	RawAssets       []any `toml:"assets"`
	RawDependencies []any `toml:"dependencies"`
}

// profileDocument 保留 debug-info 的原始类型，以兼容旧版布尔写法。
type profileDocument struct {
	Profile
	RawDebugInfo any `toml:"debug-info"`
}

// decodeTargets 依次转换目标和条件分支，错误携带目标及分支下标。
// 资源数组用于分发，表形式用于编译期嵌入，两种形式分别落入不同字段。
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

// decodeTargetDependencies 保留所有依赖的原始次序，
// 并为表形式的本地依赖单独记录公开性和整库链接要求。
// 显式的 public = false 仍然要写入映射，否则会与字符串简写混淆。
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

// decodeProfiles 统一各配置的调试信息写法。错误带上配置名，便于定位具体的 profiles 表。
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

// ValidateProfilesTOML 对内联文档复用工程配置的严格解码、兼容转换和语义校验。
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

// decodeDebugInfo 把旧布尔值转换为 full 或 none，缺省保留空值供后续继承。
// 非空字符串的取值范围由配置校验阶段检查。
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
