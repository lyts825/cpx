package resolve

import (
	"fmt"
	"slices"

	"cpx/internal/model"
)

func checkDependencyTargets(c *choice, requirements []requirement, context, target string, matches func(model.Target) bool) error {
	checkedDefault := false
	for _, req := range requirements {
		if len(req.components) == 0 {
			if checkedDefault {
				continue
			}
			checkedDefault = true
		}
		selected, missing := model.SelectDependencyTargets(c.manifest.Targets, req.components, context == "host", matches)
		if len(selected) == 0 || len(missing) > 0 {
			return fmt.Errorf("TARGET_UNSUPPORTED: %s: %s %s for %s", req.path, c.id,
				model.ComponentSelectionError(req.components, missing), target)
		}
	}
	return nil
}

func dependencyRoots(m *model.Manifest, requirements []requirement, context string, matches func(model.Target) bool) []model.Target {
	var requested []string
	defaults := false
	for _, req := range requirements {
		if len(req.components) == 0 {
			defaults = true
		} else {
			requested = append(requested, req.components...)
		}
	}
	var selected []model.Target
	if defaults {
		selected, _ = model.SelectDependencyTargets(m.Targets, nil, context == "host", matches)
	}
	if len(requested) != 0 {
		slices.Sort(requested)
		explicit, _ := model.SelectDependencyTargets(m.Targets, slices.Compact(requested), context == "host", matches)
		selected = append(selected, explicit...)
	}
	return selected
}

// The same package version can have different outgoing dependencies when an
// incoming edge changes its selected components during backtracking.
func componentDependentVisibility(m *model.Manifest, context string) bool {
	count := 0
	for _, target := range m.Targets {
		if nativeDependencyTarget(target, context) {
			count++
			if count > 1 {
				return true
			}
		}
	}
	return false
}
