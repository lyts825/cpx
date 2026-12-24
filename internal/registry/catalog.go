package registry

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"kaede/internal/model"
	"github.com/Masterminds/semver/v3"
)

// Catalog 按仓库汇总查询结果，只有分页搜索时才附带页码、覆盖情况和空结果原因。
type Catalog struct {
	Registries []CatalogRegistry `json:"registries"`
	Search     *SearchPage       `json:"search,omitempty"`
}

// CatalogRegistry 保留仓库名、当前快照摘要和版本记录。
// 离线核验还会列出已经检查的历史索引摘要。
type CatalogRegistry struct {
	Name      string           `json:"name"`
	SHA256    string           `json:"sha256"`
	Kind      string           `json:"kind,omitempty"`
	Versions  []CatalogVersion `json:"versions"`
	Snapshots []string         `json:"snapshots,omitempty"`
}

// CatalogVersion 把索引中的版本身份和供人浏览的配方摘要关联在一起。
type CatalogVersion struct {
	Version
	CatalogSummary
}

// CatalogSummary 提供搜索和展示需要的描述、许可、特性、目标条件与预编译信息，
// 不能替代完整配方。
type CatalogSummary struct {
	Description string              `json:"description,omitempty"`
	License     string              `json:"license,omitempty"`
	Features    []string            `json:"features"`
	Supports    []map[string]string `json:"supports"`
	Artifacts   []CatalogArtifact   `json:"artifacts,omitempty"`
}

// CatalogArtifact 记录预编译变体的适用条件、ABI 和回执标识，
// 用于在读取完整产物前展示兼容性信息。
type CatalogArtifact struct {
	When          map[string]string `json:"when"`
	ABI           string            `json:"abi"`
	CXXRuntime    string            `json:"cxx-runtime,omitempty"`
	ReceiptSHA256 string            `json:"receipt-sha256"`
}

// summarizePort 从已加载配方整理目录摘要。特性按名称排序，
// 缺少许可证名称时保留许可证文件位置。
func summarizePort(port *model.Manifest) CatalogSummary {
	summary := CatalogSummary{
		Description: port.Port.Description,
		License:     port.Port.License,
		Features:    append([]string{}, slices.Sorted(maps.Keys(port.Features))...),
		Supports:    append([]map[string]string{}, port.Supports...),
	}
	if summary.License == "" && port.Port.LicenseFile != "" {
		summary.License = "file: " + port.Port.LicenseFile
	}
	for _, artifact := range port.Artifacts {
		summary.Artifacts = append(summary.Artifacts, CatalogArtifact{
			When: artifact.When, ABI: artifact.ABIContract.ABI, CXXRuntime: artifact.ABIContract.CXXRuntime,
			ReceiptSHA256: artifact.ReceiptSHA256,
		})
	}
	return summary
}

// summaryVersionKey 在单包索引内用版本号与修订号共同定位摘要，避免覆盖同一版本的不同配方。
func summaryVersionKey(version Version) string {
	return fmt.Sprintf("%s#%d", version.Version, version.Revision)
}

// validateCatalogSummaries 核实每份摘要指向已收录的版本，检查文本、特性和支持条件，
// 并复用预编译产物的 ABI 校验规则。
func validateCatalogSummaries(versions []Version, summaries map[string]CatalogSummary) error {
	if len(summaries) == 0 {
		return nil
	}
	known := make(map[string]bool, len(versions))
	for _, version := range versions {
		known[summaryVersionKey(version)] = true
	}
	for key, summary := range summaries {
		if !known[key] || strings.ContainsFunc(summary.Description, unicode.IsControl) ||
			strings.ContainsFunc(summary.License, unicode.IsControl) {
			return fmt.Errorf("invalid sparse catalog summary")
		}
		for _, feature := range summary.Features {
			if !model.ValidName(feature) {
				return fmt.Errorf("invalid feature in sparse catalog summary")
			}
		}
		for _, support := range summary.Supports {
			for name, value := range support {
				if !model.ValidName(name) || value == "" || strings.ContainsFunc(value, unicode.IsControl) {
					return fmt.Errorf("invalid support condition in sparse catalog summary")
				}
			}
		}
		for _, artifact := range summary.Artifacts {
			if err := model.ValidatePrebuiltArtifactDraft(&model.PrebuiltArtifact{
				When: artifact.When, ReceiptSHA256: artifact.ReceiptSHA256,
				ABIContract: model.PrebuiltABI{ABI: artifact.ABI, CXXRuntime: artifact.CXXRuntime},
			}); err != nil || !validDigest(artifact.ReceiptSHA256) {
				return fmt.Errorf("invalid artifact in sparse catalog summary")
			}
		}
	}
	return nil
}

// catalogSummary 在锁内取出指定修订的摘要，复制切片及其中的条件映射，
// 使结果可独立交给查询调用方。
func (s *Snapshot) catalogSummary(version Version) CatalogSummary {
	s.versionsMu.Lock()
	defer s.versionsMu.Unlock()
	summary := s.summaries[version.Name][summaryVersionKey(version)]
	summary.Features = slices.Clone(summary.Features)
	summary.Supports = slices.Clone(summary.Supports)
	for i, cond := range summary.Supports {
		summary.Supports[i] = maps.Clone(cond)
	}
	summary.Artifacts = slices.Clone(summary.Artifacts)
	for i := range summary.Artifacts {
		summary.Artifacts[i].When = maps.Clone(summary.Artifacts[i].When)
	}
	return summary
}

// VerifyMirror 在空白临时缓存中核实显式提供的镜像，
// 避免现有缓存补齐镜像缺失的对象或掩盖损坏。
func VerifyMirror(ctx context.Context, mirror string) (_ Catalog, err error) {
	return VerifyMirrorWithConfig(ctx, mirror, Config{})
}

// VerifyMirrorWithConfig 使用配置的信任根验证本地镜像，清除网络路由并保持离线。
// 核验结束后统一清理临时缓存。
func VerifyMirrorWithConfig(ctx context.Context, mirror string, config Config) (_ Catalog, err error) {
	stage, err := os.MkdirTemp("", "cpx-registry-verify-")
	if err != nil {
		return Catalog{}, err
	}
	defer func() { err = errors.Join(err, removeCacheTree(stage)) }()
	config.Registries = nil
	store, err := OpenWithConfig(ctx, stage, mirror, config, FetchPolicy{}, nil)
	if err != nil {
		return Catalog{}, err
	}
	result, err := store.catalog(ctx, "", "", true, false)
	if err == nil && len(result.Registries) == 0 {
		err = fmt.Errorf("OFFLINE_OBJECT_MISSING: no registry indexes in %s", mirror)
	}
	return result, err
}

// Catalog 加载当前索引及对应的已验证配方，按选择器筛选仓库或包名。
func (s *Store) Catalog(ctx context.Context, selector string) (Catalog, error) {
	return s.catalog(ctx, selector, "", false, false)
}

// IndexCatalog 只从索引读取版本与可用摘要，以不区分大小写的包名片段筛选，无需获取配方。
func (s *Store) IndexCatalog(ctx context.Context, selector, query string) (Catalog, error) {
	return s.catalog(ctx, selector, strings.ToLower(query), false, true)
}

// catalogSources 根据查询范围选择来源。索引查询优先使用首选仓库，
// 全量查看显式镜像时只枚举本地实际提供的仓库。
func (s *Store) catalogSources(registryName string, indexOnly bool) ([]string, error) {
	var err error
	if indexOnly && registryName == "" {
		registryName, err = s.PreferredRegistry()
		if err != nil {
			return nil, err
		}
	}
	var names []string
	if indexOnly && registryName != "" {
		names = []string{registryName}
	} else if !indexOnly && registryName == "" && s.local != "" {
		local, err := s.localRegistryNames()
		if err != nil {
			return nil, err
		}
		names = slices.Sorted(maps.Keys(local))
	} else if names, err = s.Names(); err != nil {
		return nil, err
	}
	if indexOnly && len(names) == 0 {
		return nil, fmt.Errorf("REGISTRY_UNCONFIGURED: no registry available, set --registry-dir or configure a default registry")
	}
	return names, nil
}

// catalog 解析可带仓库限定的包名，逐仓库收集版本和摘要。
// 核验模式额外遍历历史记录并验证镜像内的源码及预编译对象。
func (s *Store) catalog(ctx context.Context, selector, query string, verify, indexOnly bool) (Catalog, error) {
	registryName, packageName := "", selector
	if named, pkg, qualified := strings.Cut(selector, "/"); qualified {
		registryName, packageName = named, pkg
		if !isRegistryName(registryName) || !isRegistryName(packageName) {
			return Catalog{}, fmt.Errorf("USAGE: invalid registry package %q", selector)
		}
	} else if selector != "" && !isRegistryName(selector) {
		return Catalog{}, fmt.Errorf("USAGE: invalid registry package %q", selector)
	}
	names, err := s.catalogSources(registryName, indexOnly)
	if err != nil {
		return Catalog{}, err
	}
	report := Catalog{Registries: []CatalogRegistry{}}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return Catalog{}, err
		}
		if registryName != "" && registryName != name {
			continue
		}
		snapshot, err := s.Snapshot(name, "")
		if err != nil {
			return Catalog{}, err
		}
		versions, err := snapshot.catalogVersions(ctx, packageName, query)
		if err != nil {
			return Catalog{}, err
		}
		result := CatalogRegistry{Name: name, SHA256: snapshot.SHA256, Kind: snapshot.Kind, Versions: []CatalogVersion{}}
		for _, version := range versions {
			if err := ctx.Err(); err != nil {
				return Catalog{}, err
			}
			var summary CatalogSummary
			if indexOnly {
				summary = snapshot.catalogSummary(version)
			} else {
				recipe, err := snapshot.Recipe(version)
				if err != nil {
					return Catalog{}, err
				}
				summary = summarizePort(recipe.Port)
			}
			result.Versions = append(result.Versions, CatalogVersion{Version: version, CatalogSummary: summary})
		}
		if verify {
			if result.Snapshots, err = s.verifyCatalogSnapshots(ctx, snapshot); err != nil {
				return Catalog{}, err
			}
		}
		if selector == "" && query == "" || len(result.Versions) > 0 {
			report.Registries = append(report.Registries, result)
		}
	}
	return report, nil
}

// catalogVersions 指定包名时只查该包。枚举稀疏仓库时先按名称过滤再读取对应索引，
// 完整快照则直接过滤已有版本。
func (s *Snapshot) catalogVersions(ctx context.Context, name, query string) ([]Version, error) {
	if name != "" {
		versions, err := s.PackageVersions(name)
		slices.SortFunc(versions, compareVersions)
		return versions, err
	}
	if s.sparse != nil {
		var versions []Version
		for _, pkg := range s.sparse.Packages {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !strings.Contains(strings.ToLower(pkg), query) {
				continue
			}
			loaded, err := s.PackageVersions(pkg)
			if err != nil {
				return nil, err
			}
			versions = append(versions, loaded...)
		}
		slices.SortFunc(versions, compareVersions)
		return versions, nil
	}
	versions := s.allVersions()
	return slices.DeleteFunc(versions, func(version Version) bool {
		return !strings.Contains(strings.ToLower(version.Name), query)
	}), nil
}

// allVersions 在版本锁内汇总已加载记录并稳定排序，不隐式请求尚未加载的稀疏包。
func (s *Snapshot) allVersions() []Version {
	s.versionsMu.Lock()
	defer s.versionsMu.Unlock()
	var result []Version
	for _, versions := range s.versions {
		result = append(result, versions...)
	}
	slices.SortFunc(result, compareVersions)
	return result
}

// compareVersions 先按包名升序，再按语义版本降序。版本优先级相同时比较原始字符串，
// 完全相同则优先列出更新的修订。
func compareVersions(a, b Version) int {
	if order := cmp.Compare(a.Name, b.Name); order != 0 {
		return order
	}
	// 两个版本号在索引或配方校验阶段都已通过严格语义版本检查。
	left, _ := semver.StrictNewVersion(a.Version)
	right, _ := semver.StrictNewVersion(b.Version)
	if order := right.Compare(left); order != 0 {
		return order
	}
	if order := cmp.Compare(a.Version, b.Version); order != 0 {
		return order
	}
	return cmp.Compare(b.Revision, a.Revision)
}

// verifyCatalogSnapshots 依次验证当前与历史快照。相同修订的撤回状态可以变化，
// 其他身份字段必须一致，同一内容只需核验一次。
func (s *Store) verifyCatalogSnapshots(ctx context.Context, current *Snapshot) ([]string, error) {
	known := make(map[string]Version)
	check := func(snapshot *Snapshot) error {
		for _, version := range snapshot.allVersions() {
			if err := ctx.Err(); err != nil {
				return err
			}
			id := version.id(snapshot.Name)
			identity := version
			identity.Yanked = false
			if prior, exists := known[id]; exists {
				if prior != identity {
					return fmt.Errorf("ARTIFACT_UNTRUSTED: %s changes between registry snapshots", id)
				}
				continue
			}
			recipe, err := snapshot.Recipe(version)
			if err != nil {
				return err
			}
			if err := snapshot.verifyMirrorSource(ctx, recipe); err != nil {
				return err
			}
			if err := snapshot.verifyMirrorPrebuilt(ctx, recipe); err != nil {
				return err
			}
			known[id] = identity
		}
		return nil
	}
	if err := check(current); err != nil {
		return nil, err
	}
	histories, err := historyNames(s.local, current.Name)
	if err != nil {
		return nil, err
	}
	for _, digest := range histories {
		file := filepath.Join("registries", current.Name, "snapshots", digest+".json")
		data, err := readRegular(s.local, file)
		if err != nil {
			return nil, err
		}
		snapshot, err := s.parseSnapshot(current.Name, digest, data)
		if err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: historical snapshot %s: %w", digest, err)
		}
		if err := check(snapshot); err != nil {
			return nil, err
		}
	}
	return histories, nil
}

// historyNames 逐级核实历史目录，缺失时视为空历史。
// 目录内只允许以有效摘要命名的常规 JSON 文件。
func historyNames(local, name string) ([]string, error) {
	root, err := os.OpenRoot(local)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir := filepath.Join("registries", name, "snapshots")
	for _, part := range []string{"registries", filepath.Join("registries", name), dir} {
		info, err := root.Lstat(part)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid registry history directory %s", part)
		}
	}
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(dir))
	if err != nil {
		return nil, err
	}
	var digests []string
	for _, entry := range entries {
		digest, valid := strings.CutSuffix(entry.Name(), ".json")
		if !valid || !validDigest(digest) || !entry.Type().IsRegular() {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid historical snapshot %q", entry.Name())
		}
		digests = append(digests, digest)
	}
	return digests, nil
}

// verifyMirrorSource 在临时目录重新展开镜像源码并核对基础树，
// 再用配方补丁和覆盖层重算结果摘要。纯预编译包没有此步骤。
func (s *Snapshot) verifyMirrorSource(ctx context.Context, recipe *Recipe) (err error) {
	if recipe.Version.SourceKind == PrebuiltSourceKind {
		return nil
	}
	id := recipe.Version.id(s.Name)
	inputs, err := s.sourceInputs(recipe)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(s.store.cache, "verify-source-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, removeCacheTree(work)) }()
	if err := inputs.materialize(ctx, work, recipe.strip, recipe.includeFiles, recipe.Version.ArchiveSHA256, recipe.Version.SourceTreeSHA256); err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	logical, err := loadSourceTreeRecord(work)
	if err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	patches, err := s.readPatches(recipe, "", nil)
	if err != nil {
		return err
	}
	recipeDir := filepath.Join(s.store.cache, "ports", recipe.Version.PortTreeSHA256)
	patched, err := computePatchedTree(filepath.Join(work, "tree"), logical, recipeDir, recipe.overlay, patches)
	if err != nil {
		return err
	}
	if patched != recipe.patchedTree {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: %s recipe patched tree SHA-256 mismatch: expected %s, got %s", id, recipe.patchedTree, patched)
	}
	return nil
}
