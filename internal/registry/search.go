package registry

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"kaede/internal/model"
)

// SearchPage 以包名为分页单位。同一仓库同一包下的所有匹配修订保留在同一页，
// Count 不按版本条数累加。
type SearchPage struct {
	Page            int    `json:"page"`
	Limit           int    `json:"limit"`
	Target          string `json:"target,omitempty"`
	Count           int    `json:"count"`
	HasNext         bool   `json:"has_next"`
	Status          string `json:"status"`
	UnknownCoverage int    `json:"unknown_coverage,omitempty"`
}

// Search 只读取名称匹配的索引。未指定目标时可直接按已认证的名称列表跳过前页，
// 指定目标时须检查前页各包的摘要，但无需读取配方或源码。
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
					// 缺少覆盖信息与显式声明空条件的含义不同。前者记为未知，后者表示未限制目标。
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
	// 查询无返回项时区分空仓库、名称未匹配、页码越界和目标覆盖情况，便于命令行给出针对性提示。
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

// matchesCoverage 只按目标三元组、系统和架构判断覆盖范围。宿主与特性条件仍保留在结果中，
// 选择版本后由解析器完整求值。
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
