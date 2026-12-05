package resolve

import (
	"fmt"
	"maps"
	"slices"

	"cpx/internal/model"
)

func (opt Options) hasRowSelection() bool {
	return opt.Features != nil || opt.NoDefaultFeatures || len(opt.Conditions) != 0
}

func (opt Options) validateRowSelection() error {
	if opt.WorkspacePackage != "" && !model.ValidName(opt.WorkspacePackage) {
		return fmt.Errorf("USAGE: invalid workspace package name %q", opt.WorkspacePackage)
	}
	for _, feature := range opt.Features {
		if !model.ValidName(feature) {
			return fmt.Errorf("USAGE: invalid feature name %q", feature)
		}
		if opt.NoDefaultFeatures && feature == "default" {
			return fmt.Errorf("USAGE: feature %q conflicts with --no-default-features", feature)
		}
	}
	if err := model.ValidateMatrixConditions(opt.Conditions); err != nil {
		return fmt.Errorf("USAGE: %w", err)
	}
	return nil
}

func rowFeatures(row model.ResolveTarget) (defaults bool, names []string) {
	defaults = row.RootFeatures == nil || slices.Contains(row.RootFeatures, "default")
	for _, name := range row.RootFeatures {
		if name != "default" {
			names = append(names, name)
		}
	}
	return defaults, names
}

func rootFeatures(m *model.Manifest, row model.ResolveTarget) (defaults bool, enabled []string) {
	defaults, requested := rowFeatures(row)
	for _, name := range requested {
		if _, declared := m.Features[name]; declared {
			enabled = append(enabled, name)
		}
	}
	return defaults, enabled
}

func (w *workspace) activeRow(host, target string, opt Options, allowTemporary bool) (model.ResolveTarget, bool, error) {
	row, err := w.selectRow(host, target, opt)
	if err == nil || !allowTemporary || !opt.hasRowSelection() {
		return row, false, err
	}
	// A profile selector can only select an explicitly declared legacy row.
	// Native build profiles do not change the resolution conditions.
	if _, hasProfile := opt.Conditions["profile"]; hasProfile {
		return row, false, err
	}
	if !slices.ContainsFunc(w.rows, func(row model.ResolveTarget) bool { return row.Host == host && row.Target == target }) {
		return row, false, err
	}

	row = model.ResolveTarget{Host: host, Target: target, Conditions: maps.Clone(opt.Conditions)}
	if len(row.Conditions) == 0 {
		row.Conditions = nil
	}
	if opt.NoDefaultFeatures {
		row.RootFeatures = unique(opt.Features)
	} else if features := unique(append(slices.Clone(opt.Features), "default")); len(features) > 1 {
		row.RootFeatures = features
	}
	if slices.ContainsFunc(w.rows, func(declared model.ResolveTarget) bool { return canonical(declared) == canonical(row) }) {
		return row, false, nil
	}
	return row, true, nil
}

func (w *workspace) selectRow(host, target string, opt Options) (model.ResolveTarget, error) {
	wanted := unique(opt.Features)
	wanted = slices.DeleteFunc(wanted, func(feature string) bool { return feature == "default" })
	var rows []model.ResolveTarget
	for _, row := range w.rows {
		if row.Host != host || row.Target != target {
			continue
		}
		if opt.Features != nil || opt.NoDefaultFeatures {
			defaults, features := rowFeatures(row)
			if defaults == opt.NoDefaultFeatures || !slices.Equal(features, wanted) {
				continue
			}
		}
		matches := true
		for name, value := range opt.Conditions {
			if row.Conditions[name] != value {
				matches = false
				break
			}
		}
		if matches {
			rows = append(rows, row)
		}
	}
	if len(rows) == 1 {
		return rows[0], nil
	}
	if !opt.hasRowSelection() {
		if len(rows) == 0 {
			return model.ResolveTarget{}, fmt.Errorf("LOCK_SOLUTION_MISSING: host=%s target=%s is outside workspace.resolve-targets", host, target)
		}
		for _, row := range rows {
			if row.RootFeatures == nil && len(row.Conditions) == 0 {
				return row, nil
			}
		}
		return model.ResolveTarget{}, fmt.Errorf("LOCK_SOLUTION_MISSING: host=%s target=%s has multiple rows without a unique default feature and condition row", host, target)
	}
	if len(rows) == 0 {
		return model.ResolveTarget{}, fmt.Errorf("LOCK_SOLUTION_MISSING: no declared row matches host=%s target=%s features=%v no-default-features=%t conditions=%v", host, target, wanted, opt.NoDefaultFeatures, opt.Conditions)
	}

	// Omission and ["default"] can describe the same effective row. Prefer
	// the omitted spelling so previously selected default rows stay stable.
	selected := rows[0]
	defaults, names := rowFeatures(selected)
	for _, row := range rows[1:] {
		useDefaults, features := rowFeatures(row)
		if useDefaults != defaults || !slices.Equal(names, features) || !maps.Equal(row.Conditions, selected.Conditions) {
			return model.ResolveTarget{}, fmt.Errorf("LOCK_SOLUTION_MISSING: ambiguous declared rows for host=%s target=%s features=%v conditions=%v; specify the remaining features or conditions", host, target, wanted, opt.Conditions)
		}
		if row.RootFeatures == nil {
			selected = row
		}
	}
	return selected, nil
}
