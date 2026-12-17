package model

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/Masterminds/semver/v3"
)

// InheritDependency 从工作区根继承来源和版本，保留成员声明的可见性与条件。
// 两端特性取并集，成员显式指定组件时则使用成员自己的列表。
func InheritDependency(dependency, shared Dependency) Dependency {
	dependency.Registry, dependency.Version, dependency.Path = shared.Registry, shared.Version, shared.Path
	dependency.Prefix = shared.Prefix
	dependency.URL, dependency.SHA256, dependency.Port = shared.URL, shared.SHA256, shared.Port
	features := append([]string{}, shared.Features...)
	features = append(features, dependency.Features...)
	slices.Sort(features)
	dependency.Features = slices.Compact(features)
	if len(dependency.Components) == 0 {
		dependency.Components = shared.Components
	}
	return dependency
}

// validateDependencies 检查同一张表中的名称冲突和该表可用的声明形式。
// 共享依赖描述来源，是否公开或何时启用由实际使用它的成员决定。
func validateDependencies(field string, deps map[string]Dependency, port bool) error {
	names := make(map[string]string, len(deps))
	for _, name := range sortedKeys(deps) {
		if !ValidName(name) {
			return fmt.Errorf("%s: invalid dependency name %q", field, name)
		}
		key := strings.ToLower(name)
		if previous, ok := names[key]; ok {
			return fmt.Errorf("%s: names %q and %q differ only by case", field, previous, name)
		}
		names[key] = name
		dep := deps[name]
		if dep.Workspace && (field == "workspace.dependencies" || field == "overrides" || port) {
			return fmt.Errorf("%s.%s: workspace inheritance is only supported by package dependency declarations", field, name)
		}
		if field == "dev-dependencies" && dep.Public {
			return fmt.Errorf("%s.%s: development dependencies are private", field, name)
		}
		if field == "workspace.dependencies" && (dep.Optional || dep.Public || dep.WholeArchive || len(dep.When) != 0) {
			return fmt.Errorf("%s.%s: public, optional, whole-archive and when belong on package dependency declarations", field, name)
		}
		if err := validateDependency(dep, port); err != nil {
			return fmt.Errorf("%s.%s: %w", field, name, err)
		}
		// 覆盖项只替换来源或版本，避免同时改变引用方的特性、可见性和链接方式。
		if field == "overrides" {
			if dep.URL != "" || dep.Prefix != "" {
				return fmt.Errorf("overrides.%s: URL and SDK prefix sources belong on dependency declarations", name)
			}
			if dep.Path != "" && dep.Registry != "" {
				return fmt.Errorf("overrides.%s: path and registry cannot both be set", name)
			}
			if dep.Registry == "" && dep.Version == "" && dep.Path == "" {
				return fmt.Errorf("overrides.%s: expected registry, version or path", name)
			}
			if dep.Public || dep.Optional || dep.Features != nil || dep.When != nil || dep.WholeArchive || dep.Components != nil {
				return fmt.Errorf("overrides.%s: only registry, version and path may be overridden", name)
			}
		}
	}
	return nil
}

// validateDependency 检查来源组合、版本约束和启用条件。
// 工作区继承、SDK 前缀和直连地址各有独立约束，
// 不能依赖字段出现的先后顺序决定使用哪个来源。
func validateDependency(dep Dependency, port bool) error {
	if dep.Workspace && (dep.Registry != "" || dep.Version != "" || dep.Path != "" || dep.URL != "" || dep.Prefix != "") {
		return fmt.Errorf("workspace inheritance supplies the source and version")
	}
	if dep.Prefix != "" {
		if port || dep.Path != "" || dep.Registry != "" || dep.Version != "" || dep.URL != "" {
			return fmt.Errorf("prefix is a project SDK source and cannot be combined with path, registry, version or url")
		}
		if err := validatePath(dep.Prefix, false, true); err != nil {
			return fmt.Errorf("prefix: %w", err)
		}
	}
	// 直连地址必须绑定摘要。可选的 port 只对直连来源有效。
	if dep.URL != "" {
		if err := ValidateSourceURL(dep.URL); err != nil {
			return fmt.Errorf("url: %w", err)
		}
		if !validDigest(dep.SHA256) {
			return fmt.Errorf("sha256 is required with url and must contain 64 hexadecimal digits")
		}
		if dep.Path != "" || dep.Registry != "" {
			return fmt.Errorf("url cannot be combined with path or registry")
		}
		if dep.Port != "" {
			if err := validateSourcePath(dep.Port, false); err != nil {
				return fmt.Errorf("port: %w", err)
			}
		}
	} else if dep.SHA256 != "" || dep.Port != "" {
		return fmt.Errorf("sha256 and port require url")
	}
	if dep.Registry != "" && !ValidName(dep.Registry) {
		return fmt.Errorf("invalid registry name %q", dep.Registry)
	}
	if dep.Version != "" {
		if strings.ContainsFunc(dep.Version, unicode.IsControl) {
			return fmt.Errorf("invalid version constraint %q", dep.Version)
		}
		if _, err := semver.NewConstraint(dep.Version); err != nil {
			return fmt.Errorf("invalid version constraint %q: %w", dep.Version, err)
		}
	}
	if dep.Path != "" {
		if port {
			return fmt.Errorf("path dependencies are unsupported in port.toml")
		}
		if dep.Registry != "" && dep.Version == "" {
			return fmt.Errorf("a dependency with path and registry requires a version")
		}
		if err := validatePath(dep.Path, false, true); err != nil {
			return fmt.Errorf("path: %w", err)
		}
	}
	if err := validateNames(dep.Features); err != nil {
		return fmt.Errorf("features: %w", err)
	}
	if err := ValidateComponents(dep.Components); err != nil {
		return err
	}
	if err := validateConditions(dep.When, false); err != nil {
		return fmt.Errorf("when: %w", err)
	}
	return nil
}

// validateFeatures 区分启用依赖、请求依赖特性和引用本包特性。
// 此处检查名称及引用是否合法，互斥组中哪些特性实际同时启用由求解阶段判断。
func validateFeatures(m *Manifest) error {
	for _, name := range sortedKeys(m.Features) {
		if !ValidName(name) {
			return fmt.Errorf("invalid feature name %q", name)
		}
		for _, entry := range m.Features[name] {
			if dep, ok := strings.CutPrefix(entry, "dep:"); ok {
				if !definesDependency(m, dep) {
					return fmt.Errorf("features.%s: unknown dependency %q", name, dep)
				}
				continue
			}
			if dep, feature, ok := strings.Cut(entry, "/"); ok {
				if !definesDependency(m, dep) || !ValidName(feature) {
					return fmt.Errorf("features.%s: invalid dependency feature %q", name, entry)
				}
				continue
			}
			if _, ok := m.Features[entry]; !ok {
				return fmt.Errorf("features.%s: unknown feature %q", name, entry)
			}
		}
	}
	for i, group := range m.MutexFeatures {
		if len(group) < 2 {
			return fmt.Errorf("mutex-features[%d]: at least two features are required", i)
		}
		if err := validateNames(group); err != nil {
			return fmt.Errorf("mutex-features[%d]: %w", i, err)
		}
		for _, feature := range group {
			if _, ok := m.Features[feature]; !ok {
				return fmt.Errorf("mutex-features[%d]: unknown feature %q", i, feature)
			}
		}
	}
	return nil
}

// definesDependency 在普通、构建和开发依赖中查找特性引用的名字，不要求它们当前已经启用。
func definesDependency(m *Manifest, name string) bool {
	_, target := m.Dependencies[name]
	_, host := m.BuildDependencies[name]
	_, dev := m.DevDependencies[name]
	return target || host || dev
}
