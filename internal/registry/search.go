package registry

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"cpx/internal/model"
)

// SearchPage counts package names. Never split a package's revisions across pages.
type SearchPage struct {
	Page            int    `json:"page"`
	Limit           int    `json:"limit"`
	Target          string `json:"target,omitempty"`
	Count           int    `json:"count"`
	HasNext         bool   `json:"has_next"`
	Status          string `json:"status"`
	UnknownCoverage int    `json:"unknown_coverage,omitempty"`
}

// Search reads only matching index entries. With no target filter we can skip
// earlier pages using the authenticated list of names alone. A target filter
// requires the summaries of earlier matches but never their recipes or sources.
func (s *Store) Search(ctx context.Context, source, query, target string, page, limit int) (Catalog, error) {
	if page < 1 || page > 1000000 || limit < 1 || limit > 1000 {
		return Catalog{}, fmt.Errorf("USAGE: --page must be 1..1000000 and --limit 1..1000")
	}
	if target != "" && !model.SupportedTarget(target) {
		return Catalog{}, fmt.Errorf("TARGET_UNSUPPORTED: %s", target)
	}
	if source != "" && !isRegistryName(source) {
		return Catalog{}, fmt.Errorf("USAGE: invalid registry name %q", source)
	}
	names, err := s.catalogSources(source, true)
	if err != nil {
		return Catalog{}, err
	}
	state := &SearchPage{Page: page, Limit: limit, Target: target, Status: "ok"}
	result := Catalog{Registries: []CatalogRegistry{}, Search: state}
	skip := (page - 1) * limit
	query = strings.ToLower(query)
	matched, nonempty, skipped := false, false, false
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return Catalog{}, err
		}
		snap, err := s.Snapshot(name, "")
		if err != nil {
			return Catalog{}, err
		}
		var pkgs []string
		if snap.sparse != nil {
			pkgs = slices.Clone(snap.sparse.Packages)
			slices.Sort(pkgs)
		} else {
			snap.versionsMu.Lock()
			pkgs = slices.Sorted(maps.Keys(snap.versions))
			snap.versionsMu.Unlock()
		}
		nonempty = nonempty || len(pkgs) > 0
		group := CatalogRegistry{Name: name, SHA256: snap.SHA256, Kind: snap.Kind, Versions: []CatalogVersion{}}
		for _, pkg := range pkgs {
			if err := ctx.Err(); err != nil {
				return Catalog{}, err
			}
			if !strings.Contains(strings.ToLower(pkg), query) {
				continue
			}
			matched = true
			if target == "" {
				if skip > 0 {
					skip--
					skipped = true
					continue
				}
				if state.Count == limit {
					state.HasNext = true
					break
				}
			}
			versions, err := snap.PackageVersions(pkg)
			if err != nil {
				return Catalog{}, err
			}
			slices.SortFunc(versions, compareVersions)
			var available []CatalogVersion
			unknown := false
			for _, v := range versions {
				summary := snap.catalogSummary(v)
				if target != "" {
					if summary.Supports == nil {
						unknown = true
						continue
					}
					if !matchesCoverage(summary.Supports, target) {
						continue
					}
				}
				available = append(available, CatalogVersion{Version: v, CatalogSummary: summary})
			}
			if len(available) == 0 {
				if unknown {
					state.UnknownCoverage++
				}
				continue
			}
			if skip > 0 {
				skip--
				skipped = true
				continue
			}
			if state.Count == limit {
				state.HasNext = true
				break
			}
			group.Versions = append(group.Versions, available...)
			state.Count++
		}
		if len(group.Versions) > 0 {
			result.Registries = append(result.Registries, group)
		}
		if state.HasNext {
			break
		}
	}
	if state.Count == 0 {
		switch {
		case !nonempty:
			state.Status = "empty"
		case !matched:
			state.Status = "no-match"
		case skipped:
			state.Status = "page-empty"
		case state.UnknownCoverage > 0:
			state.Status = "coverage-unknown"
		case target != "":
			state.Status = "target-unsupported"
		default:
			state.Status = "no-match"
		}
	}
	return result, nil
}

// This is a target coverage query. Host and feature conditions remain visible
// in the result and are evaluated by resolution once the caller selects a row.
func matchesCoverage(rules []map[string]string, target string) bool {
	for _, rule := range rules {
		if (rule["target"] == "" || rule["target"] == target) &&
			(rule["os"] == "" || rule["os"] == model.OSForTarget(target)) &&
			(rule["arch"] == "" || rule["arch"] == model.ArchForTarget(target)) {
			return true
		}
	}
	return len(rules) == 0
}
