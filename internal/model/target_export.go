package model

import (
	"fmt"
	"regexp"
	"strings"
)

// TargetExport 为同一个已安装的库声明 CMake 和 pkg-config 消费方使用的名称。
type TargetExport struct {
	CMakePackage    string   `toml:"cmake-package" json:"cmake-package,omitempty"`
	CMakeTargets    []string `toml:"cmake-targets" json:"cmake-targets,omitempty"`
	CMakeLegacyVars string   `toml:"cmake-legacy-vars" json:"cmake-legacy-vars,omitempty"`
	PkgConfig       []string `toml:"pkg-config" json:"pkg-config,omitempty"`
}

// exportName 用于检查导出包名、CMake 目标名片段及 pkg-config 名称，
// 允许常见的版本号与连接符。
var exportName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*$`)

// exportVariable 约束兼容旧版 CMake 用法的变量前缀，首字符必须是字母或下划线。
var exportVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateTargetExport 校验导出名、命名空间及旧式变量前缀，保留 cpx 自用的名称。
// 校验目标名时先代入合法的链接类型，以允许带占位符的导出模板。
func ValidateTargetExport(e *TargetExport) error {
	if e == nil {
		return nil
	}
	if e.CMakePackage != "" && (!exportName.MatchString(e.CMakePackage) || strings.EqualFold(e.CMakePackage, "cpx")) {
		return fmt.Errorf("invalid or reserved cmake-package %q", e.CMakePackage)
	}
	if e.CMakeLegacyVars != "" && (!exportVariable.MatchString(e.CMakeLegacyVars) || len(e.CMakeTargets) == 0) {
		return fmt.Errorf("cmake-legacy-vars requires a variable prefix and at least one cmake-targets entry")
	}
	for _, name := range e.CMakeTargets {
		parts := strings.Split(strings.ReplaceAll(name, "{linkage}", "static"), "::")
		if len(parts) > 2 || strings.EqualFold(parts[0], "cpx") {
			return fmt.Errorf("invalid or reserved CMake target %q", name)
		}
		for _, part := range parts {
			if !exportName.MatchString(part) {
				return fmt.Errorf("invalid CMake target %q", name)
			}
		}
	}
	for _, name := range e.PkgConfig {
		if !exportName.MatchString(name) {
			return fmt.Errorf("invalid pkg-config name %q", name)
		}
	}
	return nil
}
