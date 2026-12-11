package model

import (
	"fmt"
	"regexp"
	"strings"
)

// TargetExport supplies conventional names for an installed library interface.
type TargetExport struct {
	CMakePackage    string   `toml:"cmake-package" json:"cmake-package,omitempty"`
	CMakeTargets    []string `toml:"cmake-targets" json:"cmake-targets,omitempty"`
	CMakeLegacyVars string   `toml:"cmake-legacy-vars" json:"cmake-legacy-vars,omitempty"`
	PkgConfig       []string `toml:"pkg-config" json:"pkg-config,omitempty"`
}

var exportName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*$`)
var exportVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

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
