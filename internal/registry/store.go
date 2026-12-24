// Package registry 负责加载包仓库快照，校验配方、源码和预编译包，
// 并按内容摘要缓存和分发对象。
package registry

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// Store 保存一次调用使用的缓存根、可选离线输入、拉取策略和信任配置。稀疏快照延迟加载，
// metadataMu 保护共享的元数据状态。
type Store struct {
	cache           string
	local           string
	ctx             context.Context
	config          Config
	revocations     model.Revocations
	policy          FetchPolicy
	transport       ObjectTransport
	metadataMu      sync.Mutex
	sparseSnapshots map[string]*Snapshot
	seed            func() (*Store, error)
}

// Snapshot 表示一份固定的仓库视图。完整索引一次提供所有版本，
// 稀疏索引按需填充版本和摘要信息，访问共享版本表时使用 versionsMu。
type Snapshot struct {
	Name   string
	SHA256 string
	Kind   string
	Signed bool

	store       *Store
	versions    map[string][]Version
	summaries   map[string]map[string]CatalogSummary
	versionsMu  sync.Mutex
	sparse      *sparseConfigDocument
	sparseLocal bool
	signatures  SignaturePolicy
}

// Version 用包名、版本和修订号定位条目，分别记录源码、配方树、传输归档与证明的摘要。
// IndexProofSHA256 由加载流程补充，不写入版本 JSON。
// Yanked 标记已撤回的版本。求解器会跳过它，除非要沿用旧锁中选定的同一修订。
type Version struct {
	Name              string `json:"name"`
	Version           string `json:"version"`
	Revision          int    `json:"revision"`
	ArchiveSHA256     string `json:"archive-sha256,omitempty"`
	SourceKind        string `json:"source-kind,omitempty"`
	SourceTreeSHA256  string `json:"source-tree-sha256,omitempty"`
	PortTreeSHA256    string `json:"port-tree-sha256"`
	PortArchiveSHA256 string `json:"port-archive-sha256,omitempty"`
	PortProofSHA256   string `json:"port-proof-sha256,omitempty"`
	IndexProofSHA256  string `json:"-"`
	Yanked            bool   `json:"yanked,omitempty"`
}

// Recipe 将已解析的配方与来源快照绑定。保留私有版本副本、源码选择规则、补丁和覆盖层，
// 后续物化时可核对身份并复用本次解析结果。
type Recipe struct {
	Port    *model.Manifest
	Version Version

	snapshot       *Snapshot
	version        Version
	strip          int
	plainTar       bool
	includeFiles   []string
	sourceFiles    []SourceFileReference
	sourceURLs     []string
	sourceFileURLs map[string][]string
	artifacts      []model.PrebuiltArtifact
	patches        []string
	patchedTree    string
	overlay        tree
	overlaySHA256  string
}

// Open 初始化缓存并加载撤销规则，可选的本地输入支持目录或离线 ZIP。与回收器共享缓存时，
// 调用方须在使用这些对象的整个期间持有平台缓存租约。
func Open(cacheDir, registryDir string) (*Store, error) {
	if cacheDir == "" {
		return nil, fmt.Errorf("registry cache directory is required")
	}
	cache, err := filepath.Abs(cacheDir)
	if err != nil {
		return nil, err
	}
	policy, err := model.LoadRevocations()
	if err != nil {
		return nil, err
	}
	store := &Store{cache: filepath.Join(cache, "registry"), ctx: context.Background(), revocations: policy}
	if err := store.initializeLegacy(); err != nil {
		return nil, fmt.Errorf("CACHE_FAILED: initialize registry inventory: %w", err)
	}
	if registryDir != "" {
		store.local, err = filepath.Abs(registryDir)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(store.local)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: offline registry input %s: %w", store.local, err)
		}
		if err != nil {
			return nil, fmt.Errorf("offline registry input %s: %w", store.local, err)
		}
		if !info.IsDir() && strings.EqualFold(filepath.Ext(store.local), ".zip") {
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: offline registry ZIP %s is not a regular file", store.local)
			}
			store.local, err = openMirrorZIP(store.cache, store.local)
			if err != nil {
				return nil, err
			}
		}
		root, err := os.OpenRoot(store.local)
		if err != nil {
			return nil, fmt.Errorf("offline registry directory %s: %w", store.local, err)
		}
		root.Close()
	}
	return store, nil
}

// isRegistryName 同时检查仓库名的模型约束和作为单个本地路径分量的安全性。
func isRegistryName(name string) bool {
	return model.ValidName(name) && safeComponent(name)
}

// Names 合并内置来源、配置、缓存中的当前引用和本地镜像，去重后按名称排序。
// 枚举名称不会触发对象下载。
func (s *Store) Names() ([]string, error) {
	names := make(map[string]bool)
	if s.seed != nil {
		names[officialRegistryName] = true
	}
	for name := range s.config.Registries {
		names[name] = true
	}
	current := filepath.Join(s.cache, "current")
	entries, err := os.ReadDir(current)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		name, reference := strings.CutSuffix(entry.Name(), ".ref")
		if reference && entry.Type().IsRegular() && isRegistryName(name) {
			names[name] = true
		}
	}
	local, err := s.localRegistryNames()
	if err != nil {
		return nil, err
	}
	for name := range local {
		names[name] = true
	}
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	sort.Strings(result)
	return result, nil
}

// PreferredRegistry 为未限定来源的包名选择仓库。显式提供的镜像若只包含一个仓库，
// 则优先于用户配置和内置默认值。
func (s *Store) PreferredRegistry() (string, error) {
	local, err := s.localRegistryNames()
	if err != nil {
		return "", err
	}
	if len(local) == 1 {
		for name := range local {
			return name, nil
		}
	}
	return cmp.Or(s.config.defaultRegistry, s.config.builtInRegistry), nil
}

// DefaultSource 解析未限定来源的依赖。没有首选仓库时兼容旧版单仓库或名为 default 的布局，
// 仍有歧义时要求显式选择。
func (s *Store) DefaultSource() (string, error) {
	if name, err := s.PreferredRegistry(); name != "" || err != nil {
		return name, err
	}
	names, err := s.Names()
	if err != nil {
		return "", err
	}
	if len(names) == 1 {
		return names[0], nil
	}
	if slices.Contains(names, "default") {
		return "default", nil
	}
	if len(names) == 0 {
		return "", fmt.Errorf("OFFLINE_OBJECT_MISSING: no local registry is available; set --registry-dir")
	}
	return "", fmt.Errorf("SOURCE_CONFLICT: choose an explicit registry from %s", strings.Join(names, ", "))
}

// localRegistryNames 同时识别稀疏配置与传统 registries 目录，
// 仅将包含可读常规索引的传统仓库加入结果。
func (s *Store) localRegistryNames() (map[string]bool, error) {
	if s.local == "" {
		return nil, nil
	}
	names := make(map[string]bool)
	config, _, err := s.readLocalSparseConfig()
	if err != nil {
		return nil, err
	}
	if config != nil {
		names[config.Name] = true
	}
	entries, err := os.ReadDir(filepath.Join(s.local, "registries"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isRegistryName(entry.Name()) {
			continue
		}
		index, err := openRegular(s.local, filepath.Join("registries", entry.Name(), "index.json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		index.Close()
		names[entry.Name()] = true
	}
	return names, nil
}

// Snapshot 加载当前仓库快照或按摘要查找历史离线索引。
// 重放稀疏锁定记录应使用 LockedSparseSnapshot。
func (s *Store) Snapshot(name, expected string) (*Snapshot, error) {
	if name == officialRegistryName && s.seed != nil && expected == "" {
		seed, err := s.seed()
		if err != nil {
			return nil, err
		}
		return seed.Snapshot(name, expected)
	}
	if !isRegistryName(name) || expected != "" && !validDigest(expected) {
		return nil, fmt.Errorf("invalid registry snapshot identity %q SHA-256 %q", name, expected)
	}
	// 固定摘要时先尝试已验证缓存。若对象存在却损坏，保留校验错误，不用其他来源掩盖异常。
	if expected != "" {
		cached, err := s.cachedSnapshot(name, expected)
		if cached != nil || err != nil {
			return cached, err
		}
	}
	if s.local != "" {
		current := filepath.Join("registries", name, "index.json")
		if expected == "" {
			if snapshot, err := s.signedMirrorSnapshot(name); snapshot != nil || err != nil {
				return snapshot, err
			}
		}
		// 历史快照按摘要查找，导入时保留当前引用。若历史文件缺失，也可使用摘要完全相同的当前索引。
		if expected != "" {
			history := filepath.Join("registries", name, "snapshots", expected+".json")
			data, err := readRegular(s.local, history)
			switch {
			case err == nil:
				return s.importSnapshot(name, expected, data, false)
			case !errors.Is(err, fs.ErrNotExist):
				return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s snapshot %s: %w", name, expected, err)
			}
		}
		data, err := readRegular(s.local, current)
		switch {
		case err == nil && (expected == "" || digestBytes(data) == expected):
			return s.importSnapshot(name, expected, data, true)
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s current snapshot: %w", name, err)
		}
	}
	// 只有未固定历史摘要的请求才可按稀疏索引或缓存的当前引用继续解析。
	if expected == "" {
		if snapshot, err := s.sparseSnapshot(name); snapshot != nil || err != nil {
			return snapshot, err
		}
		return s.currentSnapshot(name)
	}
	return nil, s.missing("registry "+name, "index snapshot", expected)
}

// snapshotPath 以仓库名和索引摘要隔离缓存目录，允许同一仓库保留多个历史快照。
func (s *Store) snapshotPath(name, digest string) string {
	return filepath.Join(s.cache, "snapshots", name, digest)
}

// cachedSnapshot 重新读取并验证缓存索引。返回空快照且无错误代表未命中，
// 校验失败则向上报告。
func (s *Store) cachedSnapshot(name, expected string) (*Snapshot, error) {
	var snapshot *Snapshot
	_, err := verifyObject(s.snapshotPath(name, expected), func(dir string) error {
		data, err := readRegular(dir, "index.json")
		if err != nil {
			return err
		}
		snapshot, err = s.parseSnapshot(name, expected, data)
		return err
	})
	return snapshot, err
}

// currentSnapshot 从可变的当前引用取出摘要，再按固定摘要读取对象。
// 分别报告缺失引用和引用指向的快照缺失。
func (s *Store) currentSnapshot(name string) (*Snapshot, error) {
	data, err := readRegular(filepath.Join(s.cache, "current"), name+".ref")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, s.missing("registry "+name, "current index snapshot", "")
	}
	if err != nil {
		return nil, err
	}
	digest := strings.TrimSpace(string(data))
	if !validDigest(digest) {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid cached reference for registry %s", name)
	}
	snapshot, err := s.cachedSnapshot(name, digest)
	if snapshot == nil && err == nil {
		return nil, s.missing("registry "+name, "index snapshot", digest)
	}
	return snapshot, err
}

// importSnapshot 校验原始索引后将其作为不可变对象发布。
// 只有导入当前版本时才在发布成功后更新可变引用。
func (s *Store) importSnapshot(name, expected string, data []byte, current bool) (*Snapshot, error) {
	if expected == "" {
		expected = digestBytes(data)
	}
	verify := func(dir string) error {
		cached, err := readRegular(dir, "index.json")
		if err != nil {
			return err
		}
		_, err = s.parseSnapshot(name, expected, cached)
		return err
	}
	snapshot, err := s.parseSnapshot(name, expected, data)
	if err != nil {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s index %s: %w", name, expected, err)
	}
	if err := publishObject(s.snapshotPath(name, expected), verify, func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "index.json"), data, 0o644)
	}); err != nil {
		return nil, err
	}
	if current {
		if err := writeReference(filepath.Join(s.cache, "current", name+".ref"), []byte(expected+"\n")); err != nil {
			return nil, err
		}
	}
	return snapshot, nil
}

// parseSnapshot 解析传统完整索引，严格核对摘要、格式、仓库名和版本集合。
// 要求 Ed25519 签名的仓库不接受这种无签名格式。
func (s *Store) parseSnapshot(name, expected string, data []byte) (*Snapshot, error) {
	if s.config.TrustFor(name).Required {
		return nil, fmt.Errorf("required Ed25519 signatures are unavailable in the legacy index for %q", name)
	}
	if digest := digestBytes(data); digest != expected {
		return nil, fmt.Errorf("index SHA-256 mismatch for %s: expected %s, got %s", name, expected, digest)
	}
	var raw indexDocument
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF || raw.Format != 1 || raw.Name != name || raw.Versions == nil {
		return nil, fmt.Errorf("unexpected index format or registry name for %q", name)
	}
	versions, err := parseIndexVersions(name, "", raw.Versions, false)
	if err != nil {
		return nil, err
	}
	return &Snapshot{Name: name, SHA256: expected, store: s, versions: versions}, nil
}

// id 将仓库、包名、版本和修订号组合成撤销检查与错误消息共用的标识。
func (v Version) id(registry string) string {
	return fmt.Sprintf("%s/%s@%s#%d", registry, v.Name, v.Version, v.Revision)
}

// missing 在离线对象缺失的诊断中列明需要该对象的调用方、可选摘要和已检查的位置。
func (s *Store) missing(owner, kind, digest string) error {
	if digest != "" {
		kind += " SHA-256 " + digest
	}
	if s.local == "" {
		return fmt.Errorf("OFFLINE_OBJECT_MISSING: %s requires %s; checked %s", owner, kind, s.cache)
	}
	return fmt.Errorf("OFFLINE_OBJECT_MISSING: %s requires %s; checked %s and %s", owner, kind, s.local, s.cache)
}

// Versions 在锁内复制已加载的版本切片，避免调用方排序或修改结果时影响共享快照。
func (s *Snapshot) Versions(name string) []Version {
	s.versionsMu.Lock()
	defer s.versionsMu.Unlock()
	return append([]Version(nil), s.versions[name]...)
}

// Recipe 核对撤销策略、快照成员身份和签名要求，再读取或导入配方树。
// 只有内容与索引一致时才返回可用于构建的配方。
func (s *Snapshot) Recipe(version Version) (*Recipe, error) {
	id := version.id(s.Name)
	if s.store != nil {
		if err := s.store.revocations.Check(id); err != nil {
			return nil, err
		}
	}
	found := false
	// 比较完整版本记录，防止调用方保留包名和版本号却换掉摘要、修订号或证明。
	for _, candidate := range s.Versions(version.Name) {
		if candidate == version {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s does not match snapshot %s", id, s.SHA256)
	}
	if err := s.verifyPortSignature(version); err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}
	var port *model.Manifest
	var overlay tree
	var overlaySHA256 string
	verify := func(dir string) error {
		var err error
		port, overlay, overlaySHA256, err = readPortTree(dir, version)
		return err
	}
	dest := filepath.Join(s.store.cache, "ports", version.PortTreeSHA256)
	exists, err := verifyObject(dest, verify)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}
	if !exists {
		err := publishWithCleanupContext(s.store.ctx, dest, verify, func(stage string) error {
			return s.importPort(version, stage)
		}, platform.RemoveAll)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
	}
	// 保留源码地址和预编译条件的独立副本，避免公开清单后续被修改时影响已核实的取件参数。
	fileURLs := make(map[string][]string, len(port.Source.Files))
	for _, file := range port.Source.Files {
		fileURLs[file.SHA256] = append(fileURLs[file.SHA256], file.URLs...)
	}
	artifacts := slices.Clone(port.Artifacts)
	for i := range artifacts {
		artifacts[i].When = maps.Clone(artifacts[i].When)
		artifacts[i].URLs = slices.Clone(artifacts[i].URLs)
	}
	return &Recipe{Port: port, Version: version, snapshot: s, version: version,
		strip: port.Source.StripComponents, includeFiles: slices.Clone(port.Source.IncludeFiles), sourceFiles: sourceFileReferences(port.Source),
		sourceURLs: slices.Clone(port.Source.URLs), sourceFileURLs: fileURLs, artifacts: artifacts,
		patches: slices.Clone(port.Source.Patches), patchedTree: port.Source.PatchedTreeSHA256,
		overlay: overlay, overlaySHA256: overlaySHA256}, nil
}

// readPort 在完整配方树检查通过后只返回清单，供无需覆盖层数据的流程使用。
func readPort(dir string, version Version) (*model.Manifest, error) {
	port, _, _, err := readPortTree(dir, version)
	return port, err
}

// readPortTree 扫描配方树的同时保留 port.toml 原始内容，先验证整树摘要再解析清单，
// 最后核对包身份、源信息和覆盖层。
func readPortTree(dir string, version Version) (*model.Manifest, tree, string, error) {
	const manifestName = "port.toml"
	var data []byte
	entries, err := scanTreeReading(dir, false, false, manifestName, &data)
	if err != nil {
		return nil, nil, "", err
	}
	if actual := treeDigest(entries); actual != version.PortTreeSHA256 {
		return nil, nil, "", fmt.Errorf("recipe tree SHA-256 mismatch: expected %s, got %s", version.PortTreeSHA256, actual)
	}
	if entries[manifestName].Kind != fileEntry {
		return nil, nil, "", fmt.Errorf("recipe has no regular %s", manifestName)
	}
	port, err := model.ParsePort(data)
	if err != nil {
		return nil, nil, "", err
	}
	// 历史索引缺省为归档来源。只含预编译产物的配方则可省略源码段，需要按其驱动归一化后再比较。
	kind := version.SourceKind
	if kind == "" {
		kind = "archive"
	}
	if kind == PrebuiltSourceKind && port.Build.Driver == "prebuilt" && port.Source.Kind == "" {
		kind = ""
	}
	if port.Port.Name != version.Name || port.Port.Version != version.Version || port.Port.Revision != version.Revision ||
		port.Source.Kind != kind || port.Source.SHA256 != version.ArchiveSHA256 || port.Source.TreeSHA256 != version.SourceTreeSHA256 {
		return nil, nil, "", fmt.Errorf("recipe identity or source digests differ from the index")
	}
	if kind == "files" {
		if actual := sourceFileTreeDigest(port.Source.Files); actual != version.SourceTreeSHA256 {
			return nil, nil, "", fmt.Errorf("source.files tree SHA-256 mismatch: expected %s, got %s", version.SourceTreeSHA256, actual)
		}
	}
	overlay, overlaySHA256, err := recipeOverlay(entries, port.Source.PatchedTreeSHA256, len(port.Source.Patches))
	return port, overlay, overlaySHA256, err
}

// Materialize 重新确认配方所属快照并取得可用源码路径。
// 需要维持 Windows 句柄到构建结束时应使用 MaterializeForBuild。
func (s *Snapshot) Materialize(recipe *Recipe) (string, error) {
	return s.MaterializeForBuild(recipe, nil)
}

// MaterializeForBuild 检查配方和快照绑定并重新读取已验证配方。
// hold 可登记 Windows 句柄释放函数，避免源码在构建使用期间被删除。
func (s *Snapshot) MaterializeForBuild(recipe *Recipe, hold func(func() error)) (string, error) {
	if recipe == nil || recipe.snapshot != s || recipe.version != recipe.Version {
		return "", fmt.Errorf("recipe does not belong to registry snapshot %s", s.SHA256)
	}
	verified, err := s.Recipe(recipe.version)
	if err != nil {
		return "", err
	}
	return s.MaterializeResolved(verified, hold)
}

// MaterializeResolved 复用本次解析中已认证的配方，不附加项目级补丁。
// 每次新命令都应重新打开仓库并读取配方。
func (s *Snapshot) MaterializeResolved(recipe *Recipe, hold func(func() error)) (string, error) {
	dir, _, err := s.MaterializePatched(recipe, "", nil, "", hold)
	return dir, err
}

// materializeBase 取得未应用补丁或覆盖层的基础源码，按预期源码树摘要复用缓存，
// 缺失时才在暂存区展开。
func (s *Snapshot) materializeBase(recipe *Recipe, hold func(func() error)) (string, error) {
	version := recipe.version
	id := version.id(s.Name)
	inputs, err := s.sourceInputs(recipe)
	if err != nil {
		return "", fmt.Errorf("%s: %w", id, err)
	}
	return s.store.cacheSource(id, version.SourceTreeSHA256, hold, func(stage string) error {
		return inputs.materialize(context.Background(), stage, recipe.strip, recipe.includeFiles, version.ArchiveSHA256, version.SourceTreeSHA256)
	})
}

// sourceInputs 根据配方选择单个归档或逐文件来源。同一摘要只获取一次，
// 多个路径仍保留各自的文件引用。
func (s *Snapshot) sourceInputs(recipe *Recipe) (sourceInputs, error) {
	id := recipe.version.id(s.Name)
	if recipe.version.SourceKind != "files" {
		archive, err := s.store.sourceObjectFrom(s.Name, id, recipe.version.ArchiveSHA256, false, recipe.sourceURLs)
		return sourceInputs{archive: archive, plainTar: recipe.plainTar}, err
	}
	var inputs sourceInputs
	objects := make(map[string]string)
	for _, file := range recipe.sourceFiles {
		blob, exists := objects[file.SHA256]
		if !exists {
			var err error
			blob, err = s.store.sourceObjectFrom(s.Name, id+" source file "+file.Path, file.SHA256, true, recipe.sourceFileURLs[file.SHA256])
			if err != nil {
				return sourceInputs{}, err
			}
			objects[file.SHA256] = blob
		}
		inputs.files = append(inputs.files, sourceFileInput{SourceFileReference: file, root: filepath.Dir(blob), name: filepath.Base(blob)})
	}
	return inputs, nil
}

// cacheSource 将验证过的源码放入按只读布局版本划分的缓存。
func (s *Store) cacheSource(id, digest string, hold func(func() error), populate func(string) error) (string, error) {
	// 早期缓存可能仍包含可写条目。根据已核实的源对象另建只读副本，不直接修改旧对象。
	return s.cacheVerifiedTree(id, digest, s.sourcePaths(digest), hold, populate)
}

// cacheVerifiedTree 依次检查兼容的缓存位置。均未命中时在首选位置暂存、封存并发布，
// 只将验证通过的目录及其保护句柄交给调用方。
func (s *Store) cacheVerifiedTree(id, digest string, paths []string, hold func(func() error), populate func(string) error) (string, error) {
	dest := paths[0]
	var pins *sourcePins
	if hold != nil && runtime.GOOS == "windows" {
		pins = new(sourcePins)
	}
	retained := false
	defer func() {
		if !retained {
			_ = pins.close()
		}
	}()
	// 只有成功返回源码路径时才把关闭责任交给构建流程，失败路径由上面的延迟清理处理。
	verifiedPath := func(dir string) string {
		if pins != nil {
			hold(pins.close)
			retained = true
		}
		return filepath.Join(dir, "tree")
	}
	verify := func(dir string) error { return verifyPinnedSource(dir, digest, pins) }
	for _, cached := range paths {
		if exists, err := verifyObject(cached, verify); exists || err != nil {
			if err != nil {
				return "", fmt.Errorf("%s: %w", id, err)
			}
			return verifiedPath(cached), nil
		}
	}
	verifyPublication := func(dir string) error {
		if dir == dest {
			return verify(dir)
		}
		return verifySource(dir, digest)
	}
	if err := publishWithCleanupContext(s.ctx, dest, verifyPublication, func(stage string) error {
		if err := populate(stage); err != nil {
			return err
		}
		return sealSource(stage)
	}, removeSourceObject); err != nil {
		return "", fmt.Errorf("%s: %w", id, err)
	}
	if pins != nil && len(pins.files) == 0 {
		// 暂存目录在发布前必须允许重命名。发布后重新打开并禁止共享删除，再把最终路径交给编译器。
		if err := verify(dest); err != nil {
			return "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", id, err)
		}
	}
	return verifiedPath(dest), nil
}

// sourcePath 按宿主和封存布局版本选择新源码对象的写入路径，避免混用不同平台的权限约定。
func (s *Store) sourcePath(digest string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(s.cache, "sources", "windows-readonly-v2", digest)
	}
	return filepath.Join(s.cache, "sources", runtime.GOOS+"-readonly-v1", digest)
}

// sourcePaths 按优先级列出可读的封存布局。Windows 还可检查旧版只读目录，
// 新增对象始终写入首项。
func (s *Store) sourcePaths(digest string) []string {
	paths := []string{s.sourcePath(digest)}
	if runtime.GOOS == "windows" {
		paths = append(paths, filepath.Join(s.cache, "sources", "windows-readonly-v1", digest))
	}
	return paths
}

// RemoveSource 按摘要移除当前宿主兼容的封存源码对象。调用方应先独占缓存并确认已没有引用。
func (s *Store) RemoveSource(digest string) error {
	if !validDigest(digest) {
		return fmt.Errorf("invalid source tree SHA-256 %q", digest)
	}
	if err := requireSourceDirectory(filepath.Join(s.cache, "sources")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, dir := range s.sourcePaths(digest) {
		if err := requireSourceDirectory(filepath.Dir(dir)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := removeSourceObject(dir); err != nil {
			return err
		}
	}
	return nil
}

// archive 以归档模式查找源码对象，允许离线镜像中的常见压缩格式后缀。
func (s *Store) archive(owner, digest string) (string, error) {
	return s.sourceObject(owner, digest, false)
}

// sourceObject 在没有指定仓库或上游候选地址时，按摘要取得归档或原始文件对象。
func (s *Store) sourceObject(owner, digest string, raw bool) (string, error) {
	return s.sourceObjectFrom("", owner, digest, raw, nil)
}

// sourceObjectFrom 按摘要复核缓存字节，缺失时再尝试本地镜像或策略允许的上游来源。
// 原始文件和源码归档共享存储布局，但使用不同的大小上限与候选名称。
func (s *Store) sourceObjectFrom(registry, owner, digest string, raw bool, upstream []string) (string, error) {
	if !validDigest(digest) {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: invalid source SHA-256 %q", digest)
	}
	kind := "source archive"
	suffixes := append([]string{""}, sourceArchiveSuffixes...)
	if raw {
		kind = "source file"
		suffixes = []string{""}
	}
	dest := filepath.Join(s.cache, "archives", digest)
	verify := func(dir string) error {
		file, err := openRegular(dir, "archive")
		if err != nil {
			return err
		}
		defer file.Close()
		actual, _, err := hashSourceObject(file, raw)
		if err != nil {
			return err
		}
		if actual != digest {
			return fmt.Errorf("%s SHA-256 mismatch: expected %s, got %s", kind, digest, actual)
		}
		return nil
	}
	if exists, err := verifyObject(dest, verify); exists || err != nil {
		return filepath.Join(dest, "archive"), err
	}
	maxBytes := int64(maxSourceArchiveInput)
	if raw {
		maxBytes = maxSourceArchiveFile
	}
	localPaths := make([]string, 0, len(suffixes)+1)
	for _, ext := range suffixes {
		localPaths = append(localPaths, filepath.Join("archives", digest+ext))
	}
	remotePath := sparseArchivePath(digest)
	localPaths = append(localPaths, remotePath)
	err := publishWithCleanupContext(s.ctx, dest, verify, func(stage string) error {
		return s.fetchBlob(registry, "archives", owner, kind, digest, remotePath, localPaths, upstream, maxBytes, raw, filepath.Join(stage, "archive"))
	}, platform.RemoveAll)
	return filepath.Join(dest, "archive"), err
}
