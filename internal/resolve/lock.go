package resolve

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/model"
	"kaede/internal/registry"
	"github.com/Masterminds/semver/v3"
	"github.com/pelletier/go-toml/v2"
)

// lockFormat 写入当前锁文件格式。读取端仍接受格式 1，但旧格式不能使用依赖边引用。
const lockFormat = 2

// lockFile 将工作区输入摘要、可共享的来源对象和按任务区分的解分开保存，
// 使同一包在多个目标中的来源证据只需记录一次。
type lockFile struct {
	Format         int            `toml:"format"`
	ManifestSHA256 string         `toml:"manifest-sha256"`
	Registries     []registryLock `toml:"registry,omitempty"`
	Packages       []packageLock  `toml:"package,omitempty"`
	Solutions      []solutionLock `toml:"solution"`
}

// registryLock 与注册表层共享快照标识和签名状态，避免锁文件和缓存引用各自解释同一份记录。
type registryLock = registry.LockRegistryReference

// packageLock 固定一个具体包修订使用的对象。归档摘要验证下载字节，树摘要验证展开后的目录，
// 有效源码树摘要只在应用覆盖文件或补丁后出现。
//
// 按文件获取源码时，SourceFiles 逐项记录路径和摘要，取代单一的 ArchiveSHA256。
// 对于已签名的稀疏仓库，IndexProofSHA256 和 PortProofSHA256 分别固定索引和配方的签名证明。
// 核对证明后仍须校验下载内容。
type packageLock struct {
	ID                        string                         `toml:"id"`
	Kind                      string                         `toml:"kind,omitempty"`
	SourceKind                string                         `toml:"source-kind,omitempty"`
	ArchiveSHA256             string                         `toml:"archive-sha256,omitempty"`
	SourceFiles               []registry.SourceFileReference `toml:"source-files,omitempty"`
	SourceTreeSHA256          string                         `toml:"source-tree-sha256,omitempty"`
	Artifacts                 []registry.ArtifactReference   `toml:"artifacts,omitempty"`
	PortTreeSHA256            string                         `toml:"port-tree-sha256,omitempty"`
	EmbeddedManifestSHA256    string                         `toml:"embedded-manifest-sha256,omitempty"`
	StripComponents           int                            `toml:"strip-components,omitempty"`
	PortArchiveSHA256         string                         `toml:"port-archive-sha256,omitempty"`
	IndexProofSHA256          string                         `toml:"index-proof-sha256,omitempty"`
	PortProofSHA256           string                         `toml:"port-proof-sha256,omitempty"`
	PatchSHA256               []string                       `toml:"patch-sha256"`
	OverlaySHA256             string                         `toml:"overlay-sha256,omitempty"`
	EffectiveSourceTreeSHA256 string                         `toml:"effective-source-tree-sha256,omitempty"`
}

// solutionLock 按求解域和选择条件保存根特性、依赖边和预编译选择。
// EdgesFrom 仅在磁盘表示中引用更早的一组边，读入后恢复为完整列表。
type solutionLock struct {
	Domain       string            `toml:"domain"`
	Host         string            `toml:"host"`
	Target       string            `toml:"target"`
	RootFeatures []string          `toml:"root-features"`
	Selector     string            `toml:"selector-sha256"`
	Conditions   map[string]string `toml:"conditions,omitempty"`
	EdgesFrom    *int              `toml:"edges-from,omitempty"`
	Edges        []edgeLock        `toml:"edge,omitempty"`
	Artifacts    []artifactLock    `toml:"artifact,omitempty"`
}

// artifactLock 将当前解中的节点绑定到变体及其归档摘要，供重放时与包级记录交叉核对。
type artifactLock struct {
	Node    string `toml:"node"`
	Variant string `toml:"variant"`
	SHA256  string `toml:"sha256"`
}

// edgeLock 记录一条依赖的两端、使用上下文和公开性，
// 保留请求、覆盖与组件选择以便重放和解释。
type edgeLock struct {
	From       string   `toml:"from"`
	To         string   `toml:"to"`
	Name       string   `toml:"name"`
	Context    string   `toml:"context"`
	Public     bool     `toml:"public"`
	Features   []string `toml:"features"`
	Components []string `toml:"components,omitempty" json:",omitempty"`
	Request    string   `toml:"request"`
	Override   string   `toml:"override,omitempty"`
}

// parseLock 严格读取锁文件，依次检查快照、包记录和解之间的引用关系。
// 这里检查数据结构能否自洽，是否与可信的来源内容相符由求解和取回阶段另行复核。
func parseLock(data []byte) (*lockFile, error) {
	var lock lockFile
	if len(data) == 0 {
		return nil, fmt.Errorf("LOCK_SOLUTION_MISSING: kaede.lock is absent or empty; run kaede lock")
	}
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&lock); err != nil {
		return nil, fmt.Errorf("LOCK_INVALID: kaede.lock: %w", err)
	}
	if (lock.Format != 1 && lock.Format != lockFormat) || !digestValid(lock.ManifestSHA256) {
		return nil, fmt.Errorf("LOCK_INVALID: kaede.lock has an unsupported format or invalid manifest SHA-256")
	}
	registries := make(map[string]registryLock)
	for _, snapshot := range lock.Registries {
		if _, exists := registries[snapshot.Name]; !model.ValidName(snapshot.Name) || exists || !digestValid(snapshot.SHA256) ||
			snapshot.Kind != "" && snapshot.Kind != registry.SparseKind || snapshot.Signed && snapshot.Kind != registry.SparseKind {
			return nil, fmt.Errorf("LOCK_INVALID: duplicate or invalid registry snapshot %q", snapshot.Name)
		}
		registries[snapshot.Name] = snapshot
	}
	packages := make(map[string]packageLock)
	for _, p := range lock.Packages {
		if p.ID == "" || packages[p.ID].ID != "" || p.SourceKind != registry.PrebuiltSourceKind && !digestValid(p.SourceTreeSHA256) {
			return nil, fmt.Errorf("LOCK_INVALID: duplicate or invalid package record %q", p.ID)
		}
		switch p.Kind {
		case directKind:
			if p.SourceKind != "" || p.Artifacts != nil {
				return nil, fmt.Errorf("LOCK_INVALID: direct package %q has prebuilt registry fields", p.ID)
			}
			if err := p.validateDirect(); err != nil {
				return nil, err
			}
		case "":
			if !digestValid(p.PortTreeSHA256) || p.EmbeddedManifestSHA256 != "" || p.StripComponents != 0 || strings.HasPrefix(p.ID, directPrefix) {
				return nil, fmt.Errorf("LOCK_INVALID: invalid registry package record %q", p.ID)
			}
		default:
			return nil, fmt.Errorf("LOCK_INVALID: invalid source kind for package %q", p.ID)
		}
		name, _, _ := strings.Cut(p.ID, "/")
		snapshot := registries[name]
		// 索引证明与配方证明必须同时对应已签名的稀疏快照，不能单独挂在未签名来源上。
		if snapshot.Signed {
			if !digestValid(p.IndexProofSHA256) || !digestValid(p.PortProofSHA256) {
				return nil, fmt.Errorf("LOCK_INVALID: package %q requires valid index and port proof SHA-256 digests", p.ID)
			}
		} else if p.IndexProofSHA256 != "" || p.PortProofSHA256 != "" {
			return nil, fmt.Errorf("LOCK_INVALID: package %q has signature proofs without a signed sparse registry", p.ID)
		}
		if p.PortArchiveSHA256 != "" && !digestValid(p.PortArchiveSHA256) {
			return nil, fmt.Errorf("LOCK_INVALID: invalid port archive SHA-256 for %q", p.ID)
		}
		if snapshot.Kind == registry.SparseKind {
			if p.PortArchiveSHA256 == "" {
				return nil, fmt.Errorf("LOCK_INVALID: sparse package %q lacks a port archive SHA-256", p.ID)
			}
			if _, err := p.version(name); err != nil {
				return nil, err
			}
		}
		if err := p.references().ValidateSourceObjects(); err != nil {
			return nil, fmt.Errorf("LOCK_INVALID: package %q: %w", p.ID, err)
		}
		if p.SourceKind == registry.PrebuiltSourceKind && len(p.Artifacts) == 0 {
			return nil, fmt.Errorf("LOCK_INVALID: prebuilt package %q has no artifact pins", p.ID)
		}
		for i, artifact := range p.Artifacts {
			if err := artifact.Validate(); err != nil || i > 0 && p.Artifacts[i-1].Variant >= artifact.Variant {
				return nil, fmt.Errorf("LOCK_INVALID: package %q has an invalid or duplicate prebuilt artifact pin", p.ID)
			}
		}
		for _, digest := range p.PatchSHA256 {
			if !digestValid(digest) {
				return nil, fmt.Errorf("LOCK_INVALID: invalid patch SHA-256 for %q", p.ID)
			}
		}
		if p.OverlaySHA256 != "" && !digestValid(p.OverlaySHA256) {
			return nil, fmt.Errorf("LOCK_INVALID: invalid overlay SHA-256 for %q", p.ID)
		}
		// 编辑依据和结果树摘要必须成对出现，避免重放时混淆原始源码和补丁后的源码。
		edited := p.OverlaySHA256 != "" || len(p.PatchSHA256) != 0
		if !edited && p.EffectiveSourceTreeSHA256 != "" || edited && !digestValid(p.EffectiveSourceTreeSHA256) {
			return nil, fmt.Errorf("LOCK_INVALID: effective source tree SHA-256 for %q must accompany its overlay or patch hashes", p.ID)
		}
		packages[p.ID] = p
	}
	solutions := make(map[string]bool)
	for i, solution := range lock.Solutions {
		key := canonical([]string{solution.Domain, solution.Host, solution.Target, solution.Selector})
		if solution.Domain == "" || solution.Host == "" || solution.Target == "" || !digestValid(solution.Selector) || solutions[key] {
			return nil, fmt.Errorf("LOCK_INVALID: duplicate or invalid solution for %s host=%s target=%s", solution.Domain, solution.Host, solution.Target)
		}
		solutions[key] = true
		for _, edge := range solution.Edges {
			if err := model.ValidateComponents(edge.Components); err != nil {
				return nil, fmt.Errorf("LOCK_INVALID: solution %d edge %s -> %s: %w", i+1, edge.From, edge.To, err)
			}
		}
		if solution.EdgesFrom == nil {
			continue
		}
		if lock.Format == 1 {
			return nil, fmt.Errorf("LOCK_INVALID: solution %d uses edges-from in lock format 1", i+1)
		}
		// 引用采用从 1 开始的解序号。只允许指向更早且内联了非空边的解，排除前向引用和引用链。
		ref := *solution.EdgesFrom
		if solution.Edges != nil {
			return nil, fmt.Errorf("LOCK_INVALID: solution %d has both edges-from and inline edges", i+1)
		}
		if ref < 1 || ref > i {
			return nil, fmt.Errorf("LOCK_INVALID: solution %d edges-from %d must refer to an earlier solution", i+1, ref)
		}
		anchor := lock.Solutions[ref-1]
		if anchor.EdgesFrom != nil || len(anchor.Edges) == 0 {
			return nil, fmt.Errorf("LOCK_INVALID: solution %d edges-from %d must refer to nonempty inline edges", i+1, ref)
		}
	}
	// 先检查所有原始引用再统一展开。若边读边展开，后续指向引用项的非法链会看起来合法。
	usedArtifacts := make(map[string]map[string]bool)
	for i := range lock.Solutions {
		solution := &lock.Solutions[i]
		if solution.EdgesFrom != nil {
			solution.Edges = lock.Solutions[*solution.EdgesFrom-1].Edges
			solution.EdgesFrom = nil
		}
		if err := validateArtifactSelections(solution, packages); err != nil {
			return nil, err
		}
		for _, selected := range solution.Artifacts {
			id := strings.TrimPrefix(selected.Node, "host:")
			if usedArtifacts[id] == nil {
				usedArtifacts[id] = make(map[string]bool)
			}
			usedArtifacts[id][selected.Variant] = true
		}
	}
	// 纯预编译包的每个固定变体都必须被至少一行选中。原生配方另有构建期选择，因此不受此限。
	for _, p := range lock.Packages {
		if p.SourceKind == registry.PrebuiltSourceKind && len(p.Artifacts) != len(usedArtifacts[p.ID]) {
			return nil, fmt.Errorf("LOCK_INVALID: package %q has prebuilt artifact pins outside the locked matrix", p.ID)
		}
	}
	return &lock, nil
}

// validateArtifactSelections 要求每项变体选择都对应实际依赖节点及其包内固定的变体和摘要，
// 并按节点严格递增。
func validateArtifactSelections(solution *solutionLock, packages map[string]packageLock) error {
	if len(solution.Artifacts) == 0 {
		return nil
	}
	nodes := make(map[string]bool, len(solution.Edges))
	for _, edge := range solution.Edges {
		nodes[edge.To] = true
	}
	for i, selection := range solution.Artifacts {
		pkg := packages[strings.TrimPrefix(selection.Node, "host:")]
		if !nodes[selection.Node] || i > 0 && solution.Artifacts[i-1].Node >= selection.Node ||
			!slices.ContainsFunc(pkg.Artifacts, func(pin registry.ArtifactReference) bool {
				return pin.Variant == selection.Variant && pin.SHA256 == selection.SHA256
			}) {
			return fmt.Errorf("LOCK_INVALID: invalid prebuilt selection for %q in %s", selection.Node, solution.Domain)
		}
	}
	return nil
}

// marshalLock 复制解列表后再压缩重复边，避免改动供构建使用的内存图。
// 仅把相同的非空边列表替换为对首次出现位置的引用，变体仍按解独立保存。
func marshalLock(lock *lockFile) ([]byte, error) {
	document := *lock
	document.Solutions = slices.Clone(lock.Solutions)
	firstByEdges := make(map[string]int)
	for i := range document.Solutions {
		solution := &document.Solutions[i]
		if len(solution.Edges) == 0 {
			continue
		}
		key := canonical(solution.Edges)
		if ref, exists := firstByEdges[key]; exists {
			solution.EdgesFrom = &ref
			solution.Edges = nil
		} else {
			firstByEdges[key] = i + 1
		}
	}
	return toml.Marshal(document)
}

// equal 比较展开后的逻辑解。锁文件是否通过引用压缩依赖边不影响等价性。
func (s solutionLock) equal(other solutionLock) bool {
	return s.Domain == other.Domain && s.Host == other.Host && s.Target == other.Target && s.Selector == other.Selector &&
		slices.Equal(s.RootFeatures, other.RootFeatures) && maps.Equal(s.Conditions, other.Conditions) &&
		slices.Equal(s.Artifacts, other.Artifacts) &&
		slices.EqualFunc(s.Edges, other.Edges, func(a, b edgeLock) bool {
			return a.From == b.From && a.To == b.To && a.Name == b.Name && a.Context == b.Context &&
				a.Public == b.Public && a.Request == b.Request && a.Override == b.Override &&
				slices.Equal(a.Features, b.Features) && slices.Equal(a.Components, b.Components)
		})
}

// digestValid 锁文件中的 SHA-256 必须使用定长小写十六进制，保证文本比较和对象定位一致。
func digestValid(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// matching 按求解域、主机、目标和选择摘要精确查找解，缺少旧锁或对应行时返回 nil。
func (f *lockFile) matching(j job) *solutionLock {
	if f == nil {
		return nil
	}
	for i := range f.Solutions {
		entry := &f.Solutions[i]
		if entry.Domain == j.domain && entry.Host == j.row.Host && entry.Target == j.row.Target && entry.Selector == selector(j) {
			return entry
		}
	}
	return nil
}

// pkg 按包含版本和修订的完整标识定位包记录，避免误用同名包或另一来源的摘要。
func (f *lockFile) pkg(id string) *packageLock {
	for i := range f.Packages {
		if f.Packages[i].ID == id {
			return &f.Packages[i]
		}
	}
	return nil
}

// snapshot 查找指定注册表在这份锁中固定的快照，返回原记录以保留签名状态。
func (f *lockFile) snapshot(name string) *registryLock {
	for i := range f.Registries {
		snapshot := &f.Registries[i]
		if snapshot.Name == name {
			return snapshot
		}
	}
	return nil
}

// selector 对规范化的矩阵行求摘要，使特性或自定义条件不同的同平台任务可以独立重放。
func selector(j job) string {
	digest := sha256.Sum256([]byte(canonical(j.row)))
	return hex.EncodeToString(digest[:])
}

// matches 重放时除源码和配方树外，还要核对配方归档及签名证明的摘要。
func (p packageLock) matches(version registry.Version) bool {
	return p.PortArchiveSHA256 == version.PortArchiveSHA256 &&
		p.IndexProofSHA256 == version.IndexProofSHA256 && p.PortProofSHA256 == version.PortProofSHA256 &&
		p.matchesTrees(version)
}

// matchesTrees 比较内容身份和来源形式，不把重新取得的签名证明本身当成配方内容的变化。
func (p packageLock) matchesTrees(version registry.Version) bool {
	return p.PortTreeSHA256 == version.PortTreeSHA256 &&
		p.SourceTreeSHA256 == version.SourceTreeSHA256 &&
		p.ArchiveSHA256 == version.ArchiveSHA256 &&
		(len(p.SourceFiles) > 0) == (version.SourceKind == "files") &&
		(p.SourceKind == registry.PrebuiltSourceKind) == (version.SourceKind == registry.PrebuiltSourceKind)
}

// version 从精确包标识及摘要重建稀疏索引中的版本记录。
// 多文件来源由文件引用列表识别，修订号必须能按十进制原样往返。
func (p packageLock) version(registryName string) (registry.Version, error) {
	packageID, prefixOK := strings.CutPrefix(p.ID, registryName+"/")
	name, tail, atOK := strings.Cut(packageID, "@")
	version, revisionText, hashOK := strings.Cut(tail, "#")
	_, versionErr := semver.StrictNewVersion(version)
	revision, revisionErr := strconv.Atoi(revisionText)
	if !prefixOK || !atOK || !hashOK || !model.ValidName(name) || versionErr != nil ||
		revisionErr != nil || revision <= 0 || strconv.Itoa(revision) != revisionText {
		return registry.Version{}, fmt.Errorf("LOCK_INVALID: invalid sparse package identity %q", p.ID)
	}
	sourceKind := p.SourceKind
	if len(p.SourceFiles) > 0 {
		sourceKind = "files"
	}
	return registry.Version{
		Name: name, Version: version, Revision: revision, SourceKind: sourceKind,
		ArchiveSHA256: p.ArchiveSHA256, SourceTreeSHA256: p.SourceTreeSHA256,
		PortTreeSHA256: p.PortTreeSHA256, PortArchiveSHA256: p.PortArchiveSHA256,
		IndexProofSHA256: p.IndexProofSHA256, PortProofSHA256: p.PortProofSHA256,
	}, nil
}

// references 提取包依赖的缓存对象，包括签名证明、原始源码和编辑后的树，
// 供注册表保护和离线导出。
func (p packageLock) references() registry.LockPackageReference {
	return registry.LockPackageReference{
		Kind: p.Kind, EmbeddedManifestSHA256: p.EmbeddedManifestSHA256,
		SourceKind: p.SourceKind, Artifacts: p.Artifacts,
		Archive: p.ArchiveSHA256, SourceFiles: p.SourceFiles, Port: p.PortTreeSHA256, Source: p.SourceTreeSHA256,
		PortArchiveSHA256:         p.PortArchiveSHA256,
		IndexProofSHA256:          p.IndexProofSHA256,
		PortProofSHA256:           p.PortProofSHA256,
		EffectiveSourceTreeSHA256: p.EffectiveSourceTreeSHA256, PatchSHA256: p.PatchSHA256, OverlaySHA256: p.OverlaySHA256,
	}
}

// directPin 把锁内的直连来源还原为归档验证参数，保留剥离目录层数和配方或内嵌清单身份。
func (p packageLock) directPin() registry.DirectPin {
	return registry.DirectPin{
		ArchiveSHA256: p.ArchiveSHA256, SourceTreeSHA256: p.SourceTreeSHA256,
		PortTreeSHA256: p.PortTreeSHA256, ManifestSHA256: p.EmbeddedManifestSHA256,
		StripComponents: p.StripComponents, OverlaySHA256: p.OverlaySHA256,
		PatchedTreeSHA256: p.EffectiveSourceTreeSHA256,
	}
}

// validateDirect 用固定内容重新计算直连包标识。内嵌清单与独立配方互斥，
// 前者固定为修订 1，且不能携带配方补丁。
func (p packageLock) validateDirect() error {
	identity, hasPrefix := strings.CutPrefix(p.ID, directPrefix)
	coordinate, _, _ := strings.Cut(identity, "/")
	name, tail, hasAt := strings.Cut(coordinate, "@")
	version, revisionText, hasRevision := strings.Cut(tail, "#")
	_, versionErr := semver.StrictNewVersion(version)
	revision, revisionErr := strconv.Atoi(revisionText)
	if !hasPrefix || !hasAt || !hasRevision || !model.ValidName(name) || versionErr != nil ||
		revisionErr != nil || revision <= 0 || p.ID != directID(name, version, revision, p.directPin()) {
		return fmt.Errorf("LOCK_INVALID: invalid direct package identity %q", p.ID)
	}
	if !digestValid(p.ArchiveSHA256) || p.SourceFiles != nil || p.PortArchiveSHA256 != "" ||
		p.StripComponents < 0 || p.StripComponents > 2 {
		return fmt.Errorf("LOCK_INVALID: invalid direct source pins for %q", p.ID)
	}
	if p.PortTreeSHA256 == "" {
		if !digestValid(p.EmbeddedManifestSHA256) || revision != 1 || p.StripComponents > 1 ||
			len(p.PatchSHA256) != 0 || p.OverlaySHA256 != "" || p.EffectiveSourceTreeSHA256 != "" {
			return fmt.Errorf("LOCK_INVALID: invalid embedded manifest pins for %q", p.ID)
		}
	} else if !digestValid(p.PortTreeSHA256) || p.EmbeddedManifestSHA256 != "" {
		return fmt.Errorf("LOCK_INVALID: invalid authored recipe pins for %q", p.ID)
	}
	return nil
}

// fromDirectChoice 将验证后的直连包写入锁，使用内容身份和清单摘要定位，
// 避免把下载地址当成身份。
func fromDirectChoice(c *choice) packageLock {
	pin := c.direct.Pin
	return packageLock{
		ID: c.id, Kind: directKind, ArchiveSHA256: pin.ArchiveSHA256,
		SourceTreeSHA256: pin.SourceTreeSHA256, PortTreeSHA256: pin.PortTreeSHA256,
		EmbeddedManifestSHA256: pin.ManifestSHA256, StripComponents: pin.StripComponents,
		PatchSHA256: append([]string{}, c.manifest.Source.Patches...), OverlaySHA256: pin.OverlaySHA256,
		EffectiveSourceTreeSHA256: pin.PatchedTreeSHA256,
	}
}

// references 汇总工作区占用的缓存对象。SDK 前缀只出现在依赖边里，
// 要额外提取并去重，不能只遍历注册表包记录。
func (f *lockFile) references() *registry.LockReferences {
	if f == nil {
		return nil
	}
	references := &registry.LockReferences{Format: f.Format, ManifestSHA256: f.ManifestSHA256, Registries: f.Registries}
	for _, p := range f.Packages {
		references.Packages = append(references.Packages, p.references())
	}
	prefixes := make(map[string]bool)
	for _, solution := range f.Solutions {
		for _, edge := range solution.Edges {
			if strings.HasPrefix(strings.TrimPrefix(edge.To, "host:"), prefixSource) {
				prefixes[edge.To] = true
			}
		}
	}
	if len(prefixes) != 0 {
		var sdkReferences registry.LockSolutionReference
		for _, to := range sortedKeys(prefixes) {
			sdkReferences.Edges = append(sdkReferences.Edges, registry.LockEdgeReference{To: to})
		}
		references.Solutions = []registry.LockSolutionReference{sdkReferences}
	}
	return references
}

// fromChoice 从注册表版本和已验证配方构造包记录。先记配方补丁，
// 再按声明顺序追加工作区补丁。
func fromChoice(c *choice, patches []model.Patch) packageLock {
	p := packageLock{
		ID: c.id, ArchiveSHA256: c.versionRecord.ArchiveSHA256,
		SourceTreeSHA256: c.versionRecord.SourceTreeSHA256, PortTreeSHA256: c.versionRecord.PortTreeSHA256,
		PortArchiveSHA256: c.versionRecord.PortArchiveSHA256,
		IndexProofSHA256:  c.versionRecord.IndexProofSHA256,
		PortProofSHA256:   c.versionRecord.PortProofSHA256,
		PatchSHA256:       append([]string{}, c.manifest.Source.Patches...),
	}
	if c.recipe != nil {
		p.SourceFiles = c.recipe.SourceFiles()
		p.OverlaySHA256 = c.recipe.OverlaySHA256()
	}
	if c.versionRecord.SourceKind == registry.PrebuiltSourceKind {
		p.SourceKind = registry.PrebuiltSourceKind
	}
	for _, patch := range patches {
		p.PatchSHA256 = append(p.PatchSHA256, patch.SHA256)
	}
	return p
}

// preferences 按上下文和依赖名还原上次选择。主机标记已经包含在键中，
// 值保留无前缀的候选标识。
func (s *solutionLock) preferences() map[packageKey]string {
	preferred := make(map[packageKey]string)
	if s == nil {
		return preferred
	}
	for _, edge := range s.Edges {
		if edge.Name != "" {
			preferred[packageKey{edge.Context, edge.Name}] = strings.TrimPrefix(edge.To, "host:")
		}
	}
	return preferred
}

// lockedSolution 将当前图投影为可重放的解。显式排序变体和边，
// 避免映射遍历顺序影响锁文件字节。
func lockedSolution(j job, nodes map[packageKey]*choice, state *solutionState) solutionLock {
	locked := solutionLock{
		Domain: j.domain, Host: j.row.Host, Target: j.row.Target, Selector: selector(j),
		Conditions: j.row.Conditions, RootFeatures: state.features[state.root],
	}
	for _, parent := range orderedPackages(state.edges) {
		from := nodes[parent].nodeID(parent)
		for _, edge := range state.edges[parent] {
			locked.Edges = append(locked.Edges, edgeLock{
				From: from, To: nodes[edge.child].nodeID(edge.child), Name: edge.alias,
				Context: edge.child.context, Public: edge.public, Features: edge.features, Components: edge.components,
				Request: edge.original, Override: edge.override,
			})
		}
	}
	for key, variant := range state.artifacts {
		locked.Artifacts = append(locked.Artifacts, artifactLock{Node: nodes[key].nodeID(key), Variant: variant.VariantID(), SHA256: variant.SHA256})
	}
	slices.SortFunc(locked.Artifacts, func(a, b artifactLock) int { return strings.Compare(a.Node, b.Node) })
	slices.SortFunc(locked.Edges, func(a, b edgeLock) int {
		return strings.Compare(canonical([]string{a.From, a.Context, a.Name, a.To}), canonical([]string{b.From, b.Context, b.Name, b.To}))
	})
	return locked
}
