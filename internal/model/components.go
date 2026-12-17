package model

import (
	"fmt"
	"slices"
	"strings"
)

// ValidateComponents 检查组件名称在不区分大小写的文件系统上是否仍能唯一定位目标。
func ValidateComponents(components []string) error {
	seen := make(map[string]bool, len(components))
	for _, name := range components {
		if !ValidName(name) {
			return fmt.Errorf("components: invalid name %q", name)
		}
		folded := strings.ToLower(name)
		if seen[folded] {
			return fmt.Errorf("components: duplicate name %q", name)
		}
		seen[folded] = true
	}
	return nil
}

// LibraryTarget 判断目标能否作为库依赖使用，包含无需链接的纯头文件目标。
func LibraryTarget(kind string) bool {
	switch kind {
	case "lib", "staticlib", "sharedlib", "header-only":
		return true
	}
	return false
}

// SelectDependencyTargets 按提供方的声明顺序筛选组件。未指定组件时遵守库的默认导出开关，
// 显式指定时仍须通过平台条件检查。只有主机依赖可以选取可执行工具。
func SelectDependencyTargets(targets []Target, components []string, host bool, matches func(Target) bool) (selected []Target, missing []string) {
	for _, target := range targets {
		library := LibraryTarget(target.Kind)
		if !library && !(host && target.Kind == "bin") {
			continue
		}
		if len(components) != 0 {
			if !slices.Contains(components, target.Name) {
				continue
			}
		} else if library && target.DefaultExport != nil && !*target.DefaultExport {
			continue
		}
		if matches(target) {
			selected = append(selected, target)
		}
	}
	// 从实际选中结果反查未满足的请求，包含名称存在但在当前平台不可用的组件。
	for _, component := range components {
		if !slices.ContainsFunc(selected, func(target Target) bool { return target.Name == component }) {
			missing = append(missing, component)
		}
	}
	return selected, missing
}

// ComponentSelectionError 区分没有可用的默认导出和指定组件缺失，
// 让调用方知道应检查哪一类配置。
func ComponentSelectionError(components, missing []string) string {
	if len(components) == 0 {
		return "has no applicable default-export library or host tool"
	}
	return "has unavailable components: " + strings.Join(missing, ", ")
}
