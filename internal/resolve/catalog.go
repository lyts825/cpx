package resolve

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

// candidateCatalog 按来源保存同一求解变量的候选，并维护一张连续编号表，
// 供区间运算与按编号回查。
type candidateCatalog struct {
	bySource map[string][]*choice
	choices  []*choice
}

// catalog 按需创建候选表，主机和目标上下文分别编号。
func (s *solver) catalog(key packageKey) *candidateCatalog {
	cat := s.catalogs[key]
	if cat == nil {
		cat = &candidateCatalog{bySource: make(map[string][]*choice)}
		s.catalogs[key] = cat
	}
	return cat
}

// add 把一个来源的有序候选追加到表尾。编号从 1 开始，0 留给缺席状态，
// 旧编号不可重排，否则已经学习的版本约束会指向其他候选。
func (cat *candidateCatalog) add(source string, choices []*choice) {
	for i, candidate := range choices {
		candidate.rank = len(cat.choices) + i + 1
	}
	cat.bySource[source] = choices
	cat.choices = append(cat.choices, choices...)
}

// sourceChoices 按需从各来源加载候选。SDK 前缀、直连包和本地路径各自提供一个候选，
// 注册表则先读取索引，直到实际尝试某个版本时才加载完整配方。
func (s *solver) sourceChoices(key packageKey, source, path string) ([]*choice, error) {
	cat := s.catalog(key)
	if choices, exists := cat.bySource[source]; exists {
		return choices, nil
	}
	if strings.HasPrefix(source, prefixSource) {
		candidate, err := s.prefixChoice(key, source, path)
		if err != nil {
			return nil, err
		}
		choices := []*choice{candidate}
		cat.add(source, choices)
		return choices, nil
	}
	if strings.HasPrefix(source, directPrefix) {
		candidate, err := s.directChoice(key, source, path)
		if err != nil {
			return nil, err
		}
		choices := []*choice{candidate}
		cat.add(source, choices)
		return choices, nil
	}
	if local := s.workspace.locals[source]; local != nil {
		if local.err != nil {
			if errors.Is(local.err, os.ErrNotExist) {
				return nil, unavailableMetadata{fmt.Errorf("OFFLINE_OBJECT_MISSING: %s: path dependency at %s: %w", path, source, local.err)}
			}
			return nil, fmt.Errorf("MANIFEST_INVALID: %s: path dependency at %s: %w", path, source, local.err)
		}
		if local.manifest.Package.Name != key.name {
			return nil, fmt.Errorf("SOURCE_CONFLICT: %s: path %s contains package %q", path, local.dir, local.manifest.Package.Name)
		}
		choices := []*choice{{id: local.id, source: source, version: local.manifest.Package.Version, local: local, manifest: local.manifest}}
		cat.add(source, choices)
		return choices, nil
	}
	snapshot, err := s.snapshot(source)
	if err != nil {
		return nil, unavailableMetadata{fmt.Errorf("%s: %w", path, err)}
	}
	versions, err := snapshot.PackageVersions(key.name)
	if err != nil {
		return nil, unavailableMetadata{fmt.Errorf("%s: %w", path, err)}
	}
	var choices []*choice
	for _, version := range versions {
		id := packageID(snapshot.Name, version)
		preferred := id == s.preferred[key]
		// 已撤回的版本只允许沿用旧选择。锁定模式也只考虑锁中选定的版本和修订。
		if (version.Yanked || s.pinned != nil) && !preferred {
			continue
		}
		candidate := &choice{id: id, source: source, version: version.Version, snapshot: snapshot, versionRecord: version}
		if s.pinned != nil {
			if record := s.pinned.pkg(id); record == nil || !record.matches(version) {
				return nil, fmt.Errorf("LOCK_INVALID: package record for %s differs from snapshot %s", id, snapshot.SHA256)
			}
		} else if preferred {
			if err := s.verifyPreviousCandidate(candidate); err != nil {
				return nil, err
			}
		}
		choices = append(choices, candidate)
	}
	if len(choices) == 0 && s.pinned != nil {
		return nil, fmt.Errorf("LOCK_INVALID: %s has no locked candidate for %s", path, key.name)
	}
	if len(versions) == 0 {
		return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: %s: package %s missing from registry %s snapshot %s", path, key.name, source, snapshot.SHA256)
	}
	slices.SortFunc(choices, s.catalogOrder)
	cat.add(source, choices)
	return choices, nil
}

// catalogOrder 先按语义版本升序，再比较配方修订，最后用标识消除并列，让候选编号稳定。
func (s *solver) catalogOrder(a, b *choice) int {
	x, y := s.parsedVersion(a.version), s.parsedVersion(b.version)
	if x != nil && y != nil {
		if order := x.Compare(y); order != 0 {
			return order
		}
	} else if order := strings.Compare(a.version, b.version); order != 0 {
		return order
	}
	if a.versionRecord.Revision < b.versionRecord.Revision {
		return -1
	}
	if a.versionRecord.Revision > b.versionRecord.Revision {
		return 1
	}
	return strings.Compare(b.id, a.id)
}

// betterChoice 在可行候选中优先保留旧锁选择。没有旧选择时，优先使用较新的版本和修订。
func (s *solver) betterChoice(key packageKey, a, b *choice) bool {
	preferred := s.preferred[key]
	if (a.id == preferred) != (b.id == preferred) {
		return a.id == preferred
	}
	return s.catalogOrder(a, b) > 0
}

// projectedVersions 将版本谓词映射到实际候选编号，只合并彼此相邻的匹配项，
// 保留预发布等条件造成的空隙。
func projectedVersions(choices []*choice, matches func(*choice) bool) versionSet {
	var intervals versionSet
	for _, candidate := range choices {
		if !matches(candidate) {
			continue
		}
		last := len(intervals) - 1
		if last >= 0 && intervals[last].hi == candidate.rank {
			intervals[last].hi++
		} else {
			intervals = append(intervals, versionInterval{candidate.rank, candidate.rank + 1})
		}
	}
	return intervals
}

// loadCandidate 为即将尝试的注册表候选加载配方，同一包修订跨任务共享。
// 获取失败属于元数据不可用，不能把它当作版本约束冲突。
func (s *solver) loadCandidate(candidate *choice, path string) error {
	if candidate.recipe != nil || candidate.snapshot == nil {
		return nil
	}
	if err := s.verifyPreviousCandidate(candidate); err != nil {
		return err
	}
	recipe := s.recipes[candidate.id]
	if recipe == nil {
		var err error
		recipe, err = candidate.snapshot.Recipe(candidate.versionRecord)
		if err != nil {
			return unavailableMetadata{fmt.Errorf("%s: %w", path, err)}
		}
		s.recipes[candidate.id] = recipe
	}
	candidate.recipe, candidate.manifest = recipe, recipe.Port
	return nil
}

// verifyPreviousCandidate 对照旧锁检查同一包修订的不可变内容。
// 双方都有配方归档摘要时还要比较传输字节，
// 即使刷新注册表，也不能用原修订号悄悄替换源码或配方。
func (s *solver) verifyPreviousCandidate(candidate *choice) error {
	if s.previous == nil {
		return nil
	}
	if record := s.previous.pkg(candidate.id); record != nil {
		v := candidate.versionRecord
		wireChanged := record.PortArchiveSHA256 != "" && v.PortArchiveSHA256 != "" && record.PortArchiveSHA256 != v.PortArchiveSHA256
		if wireChanged || !record.matchesTrees(v) {
			return unavailableMetadata{fmt.Errorf("ARTIFACT_UNTRUSTED: %s changed immutable content in registry snapshot %s; publish a new recipe revision", candidate.id, candidate.snapshot.SHA256)}
		}
	}
	return nil
}
