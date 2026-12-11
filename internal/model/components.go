package model

import (
	"fmt"
	"slices"
	"strings"
)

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

func LibraryTarget(kind string) bool {
	switch kind {
	case "lib", "staticlib", "sharedlib", "header-only":
		return true
	}
	return false
}

// SelectDependencyTargets selects matching components in the order declared
// by the supplier. Host edges may also select executable tools.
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
	for _, component := range components {
		if !slices.ContainsFunc(selected, func(target Target) bool { return target.Name == component }) {
			missing = append(missing, component)
		}
	}
	return selected, missing
}

func ComponentSelectionError(components, missing []string) string {
	if len(components) == 0 {
		return "has no applicable default-export library or host tool"
	}
	return "has unavailable components: " + strings.Join(missing, ", ")
}
