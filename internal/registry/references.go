package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/platform"
	"github.com/pelletier/go-toml/v2"
)

// workspaceRecords 保存按工作区绝对路径摘要命名的引用记录，
// 供缓存回收时定位需要复查的锁文件。
const workspaceRecords = "workspace-refs"

// workspaceRecord 按工作区登记已验证的锁引用、待发布的候选引用和导入镜像所含的快照。
// 回收时再与磁盘上的锁核对。
type workspaceRecord struct {
	Workspace string              `json:"workspace"`
	Lock      []string            `json:"lock,omitempty"`
	Pending   []string            `json:"pending,omitempty"`
	Mirrors   map[string][]string `json:"mirrors,omitempty"`
}

// LockReferences 只解码锁文件中定位缓存对象所需的字段，
// 使仓库层无需依赖完整的依赖解析模型。
type LockReferences struct {
	Format         int                     `toml:"format"`
	ManifestSHA256 string                  `toml:"manifest-sha256"`
	Registries     []LockRegistryReference `toml:"registry"`
	Packages       []LockPackageReference  `toml:"package"`
	Solutions      []LockSolutionReference `toml:"solution"`
}

// LockSolutionReference 提取一个解中的内联依赖边，用于查找没有单独包记录的 SDK 前缀。
type LockSolutionReference struct {
	Edges []LockEdgeReference `toml:"edge"`
}

// LockEdgeReference 保留边的目标身份，其中可能带有宿主标记和 SDK 内容摘要。
type LockEdgeReference struct {
	To string `toml:"to"`
}

// LockRegistryReference 记录仓库快照的身份与签名状态，
// 决定保留历史快照、稀疏镜像关联及签名证据的范围。
type LockRegistryReference struct {
	Name   string `toml:"name"`
	SHA256 string `toml:"snapshot-sha256"`
	Kind   string `toml:"kind,omitempty"`
	Signed bool   `toml:"signed,omitempty"`
}

// LockPackageReference 汇集单个锁定包的输入、配方、产物与证据摘要。
// 原始源码树和打过补丁的有效源码树可以同时存在。
type LockPackageReference struct {
	Kind                      string                `toml:"kind,omitempty"`
	SourceKind                string                `toml:"source-kind,omitempty"`
	Artifacts                 []ArtifactReference   `toml:"artifacts,omitempty"`
	Archive                   string                `toml:"archive-sha256,omitempty"`
	SourceFiles               []SourceFileReference `toml:"source-files,omitempty"`
	Port                      string                `toml:"port-tree-sha256"`
	PortArchiveSHA256         string                `toml:"port-archive-sha256,omitempty"`
	EmbeddedManifestSHA256    string                `toml:"embedded-manifest-sha256,omitempty"`
	IndexProofSHA256          string                `toml:"index-proof-sha256,omitempty"`
	PortProofSHA256           string                `toml:"port-proof-sha256,omitempty"`
	Source                    string                `toml:"source-tree-sha256"`
	EffectiveSourceTreeSHA256 string                `toml:"effective-source-tree-sha256,omitempty"`
	PatchSHA256               []string              `toml:"patch-sha256,omitempty"`
	OverlaySHA256             string                `toml:"overlay-sha256,omitempty"`
}

// ValidateSourceObjects 在下载或登记保留对象之前校验输入摘要。
// 源码配方只能引用一个归档或按路径严格升序排列的一组文件，
// 纯预编译配方必须提供产物且不得混入源码。
func (p LockPackageReference) ValidateSourceObjects() error {
	if p.SourceKind == PrebuiltSourceKind {
		if p.Archive != "" || p.SourceFiles != nil || p.Source != "" || len(p.Artifacts) == 0 {
			return fmt.Errorf("a prebuilt-only lock requires artifact pins and cannot contain source inputs")
		}
		return nil
	}
	if p.SourceFiles == nil {
		if !validDigest(p.Archive) {
			return fmt.Errorf("invalid locked archive digest")
		}
		return nil
	}
	if p.Archive != "" || len(p.SourceFiles) == 0 {
		return fmt.Errorf("expected either a locked archive or a nonempty source-files list")
	}
	for i, file := range p.SourceFiles {
		if !portablePath(file.Path) || !validDigest(file.SHA256) || i > 0 && p.SourceFiles[i-1].Path >= file.Path {
			return fmt.Errorf("invalid, duplicate or out-of-order locked source file %q", file.Path)
		}
	}
	return nil
}

// lockObjects 将锁文件字节解码为仓库引用，再统一执行格式和摘要校验，
// 防止部分解析的结果进入回收决策。
func lockObjects(data []byte) ([]string, error) {
	var lock LockReferences
	if err := toml.Unmarshal(data, &lock); err != nil {
		return nil, err
	}
	return lock.objects()
}

// objects 将锁中的各类内容身份转换成排序、去重的缓存键。nil 表示调用方未提供这份锁，
// 区别于已验证但没有对象的锁。
func (lock *LockReferences) objects() ([]string, error) {
	if lock == nil {
		return nil, nil
	}
	if (lock.Format != 1 && lock.Format != 2) || !validDigest(lock.ManifestSHA256) {
		return nil, fmt.Errorf("unsupported lock format or invalid resolution input digest")
	}
	objects := make([]string, 0, len(lock.Registries)+3*len(lock.Packages))
	for _, registry := range lock.Registries {
		if !isRegistryName(registry.Name) || !validDigest(registry.SHA256) {
			return nil, fmt.Errorf("invalid locked snapshot for registry %q", registry.Name)
		}
		switch registry.Kind {
		case "":
			if registry.Signed {
				return nil, fmt.Errorf("invalid signature flag for historical snapshot %q", registry.Name)
			}
			objects = append(objects, snapshotObject(registry.Name, registry.SHA256))
		case "sparse":
			// 稀疏候选已写入锁文件。这里保留可关联导入 ZIP 的身份，
			// 无需把会变化的元数据头当成锁定对象。
			objects = append(objects, "sparse/"+registry.Name+"/"+registry.SHA256)
			if registry.Signed {
				objects = append(objects, "proofs/"+registry.SHA256)
			}
		default:
			return nil, fmt.Errorf("unknown registry kind %q", registry.Kind)
		}
	}
	for _, p := range lock.Packages {
		// 直接依赖可以使用源码内嵌清单代替独立配方树，此时仍须有有效的内嵌清单摘要。
		embedded := p.Kind == "direct" && p.Port == "" && validDigest(p.EmbeddedManifestSHA256)
		if (!embedded && !validDigest(p.Port)) || (p.SourceKind != PrebuiltSourceKind && !validDigest(p.Source)) {
			return nil, fmt.Errorf("invalid locked package object digest")
		}
		if err := p.ValidateSourceObjects(); err != nil {
			return nil, err
		}
		if p.Source != "" {
			objects = append(objects, "sources/"+p.Source)
		}
		// 同时保留下载归档、解包后的产物树和可选的收据证据，以支持离线重新校验。
		for _, artifact := range p.Artifacts {
			if err := artifact.Validate(); err != nil {
				return nil, err
			}
			objects = append(objects, "archives/"+artifact.SHA256, "prebuilt/"+artifact.TreeSHA256)
			if artifact.ReceiptProofSHA256 != "" {
				objects = append(objects, "proofs/"+artifact.ReceiptProofSHA256)
			}
		}
		if p.Port != "" {
			objects = append(objects, "ports/"+p.Port)
		}
		for _, proof := range []string{p.IndexProofSHA256, p.PortProofSHA256} {
			if proof != "" {
				if !validDigest(proof) {
					return nil, fmt.Errorf("invalid locked signature evidence digest")
				}
				objects = append(objects, "proofs/"+proof)
			}
		}
		if p.PortArchiveSHA256 != "" {
			if !validDigest(p.PortArchiveSHA256) {
				return nil, fmt.Errorf("invalid locked port archive digest")
			}
			objects = append(objects, "port-archives/"+p.PortArchiveSHA256)
		}
		if p.Archive != "" {
			objects = append(objects, "archives/"+p.Archive)
		}
		for _, file := range p.SourceFiles {
			objects = append(objects, "archives/"+file.SHA256)
		}
		// 对应用补丁或覆盖层后的源码树单独建键。补丁摘要用于核实输入，本身不对应独立的源码树。
		if p.EffectiveSourceTreeSHA256 != "" {
			if !validDigest(p.EffectiveSourceTreeSHA256) {
				return nil, fmt.Errorf("invalid locked effective source tree digest")
			}
			objects = append(objects, "sources/"+p.EffectiveSourceTreeSHA256)
		}
		for _, digest := range p.PatchSHA256 {
			if !validDigest(digest) {
				return nil, fmt.Errorf("invalid locked patch digest")
			}
		}
		if p.OverlaySHA256 != "" && (!validDigest(p.OverlaySHA256) || p.EffectiveSourceTreeSHA256 == "") {
			return nil, fmt.Errorf("invalid locked overlay or missing effective source tree digest")
		}
	}
	// 紧凑格式的解会复用先前的内联边表。逐个扫描实际存储的边表即可覆盖这些解引用的 SDK。
	for _, solution := range lock.Solutions {
		for _, edge := range solution.Edges {
			id, ok := strings.CutPrefix(strings.TrimPrefix(edge.To, "host:"), "prefix:")
			if !ok {
				continue
			}
			identity, digest, ok := strings.Cut(id, "#")
			if !ok || identity == "" || !validDigest(digest) {
				return nil, fmt.Errorf("invalid SDK prefix lock identity %q", edge.To)
			}
			objects = append(objects, "sdk/"+digest)
		}
	}
	slices.Sort(objects)
	return slices.Compact(objects), nil
}

// snapshotObject 组合仓库名和快照摘要，生成与快照缓存目录对应的逻辑键。
func snapshotObject(name, digest string) string {
	return "snapshots/" + name + "/" + digest
}

// workspaceRecordName 用工作区路径的摘要生成登记文件名。Windows 下先统一为小写，
// 避免路径大小写差异产生多份记录。
func workspaceRecordName(workspace string) string {
	if runtime.GOOS == "windows" {
		workspace = strings.ToLower(workspace)
	}
	return digestBytes([]byte(workspace)) + ".json"
}

// RegisterWorkspace 在发布新锁之前登记已核实的磁盘锁和可选的候选锁。
// 回收时仍以实际落盘的锁为准，发布失败不会让候选引用取代原引用。
func (s *Store) RegisterWorkspace(workspace string, verifiedLock, nextLock []byte) error {
	var verified, pending []string
	var err error
	if verifiedLock != nil {
		verified, err = lockObjects(verifiedLock)
		if err != nil {
			return err
		}
	}
	if nextLock != nil {
		pending, err = lockObjects(nextLock)
		if err != nil {
			return err
		}
	}
	return s.registerWorkspace(workspace, verified, pending)
}

// RegisterWorkspaceReferences 复用已解析的锁引用进行登记。
// verifiedLock 为 nil 时沿用已有的磁盘锁引用，nextLock 为 nil 时清除候选引用。
func (s *Store) RegisterWorkspaceReferences(workspace string, verifiedLock, nextLock *LockReferences) error {
	verified, err := verifiedLock.objects()
	if err != nil {
		return err
	}
	pending, err := nextLock.objects()
	if err != nil {
		return err
	}
	return s.registerWorkspace(workspace, verified, pending)
}

// registerWorkspace 按工作区绝对路径更新引用文件。无变化时跳过加锁和写盘，
// 需要修改时在独占租约内重读并合并最新记录。
func (s *Store) registerWorkspace(workspace string, verified, pending []string) error {
	if !filepath.IsAbs(workspace) {
		return fmt.Errorf("workspace reference must use an absolute path")
	}
	dir := filepath.Join(s.cache, workspaceRecords)
	name := workspaceRecordName(workspace)
	mirror := s.importedMirror()
	record, err := readWorkspaceRecord(dir, name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read registry reference for %s: %w", workspace, err)
	}
	if len(verified)+len(pending) == 0 && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil && !record.update(verified, pending, mirror) {
		return nil
	}
	if err := ensureRegistryDirectory(dir); err != nil {
		return err
	}
	release, err := platform.LeaseFile(context.Background(), filepath.Join(dir, name+".lock"), platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
	// 租约外的读取只用于快速判断。等待租约期间其他进程可能已登记新的快照或镜像。
	record, err = readWorkspaceRecord(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		record = workspaceRecord{Workspace: workspace}
	} else if err != nil {
		return fmt.Errorf("read registry reference for %s: %w", workspace, err)
	}
	if !record.update(verified, pending, mirror) {
		return nil
	}
	content, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return platform.WriteFile(filepath.Join(dir, name), content, 0o600)
}

// update 合并已验证与候选引用，报告是否需要写盘。
// 仅当镜像关联的快照全部退出两组引用时才移除该关联。
func (r *workspaceRecord) update(verified, pending []string, mirror string) bool {
	changed := verified != nil && !slices.Equal(r.Lock, verified)
	if changed {
		r.Lock = verified
	}
	if !slices.Equal(r.Pending, pending) {
		r.Pending = pending
		changed = true
	}
	if mirror != "" {
		var snapshots []string
		for _, objects := range [][]string{r.Lock, pending} {
			for _, object := range objects {
				if registrySnapshotReference(object) {
					snapshots = append(snapshots, object)
				}
			}
		}
		slices.Sort(snapshots)
		snapshots = slices.Compact(snapshots)
		if len(snapshots) > 0 && !slices.Equal(r.Mirrors[mirror], snapshots) {
			if r.Mirrors == nil {
				r.Mirrors = make(map[string][]string)
			}
			r.Mirrors[mirror] = snapshots
			changed = true
		}
	}
	for digest, snapshots := range r.Mirrors {
		if !slices.ContainsFunc(snapshots, func(snapshot string) bool {
			return slices.Contains(r.Lock, snapshot) || slices.Contains(pending, snapshot)
		}) {
			delete(r.Mirrors, digest)
			changed = true
		}
	}
	return changed
}

// importedMirror 识别直接位于缓存 mirrors 目录下、以摘要命名的导入镜像。
// 普通本地仓库不参与镜像保留。
func (s *Store) importedMirror() string {
	if s.local == "" {
		return ""
	}
	relative, err := filepath.Rel(filepath.Join(s.cache, "mirrors"), s.local)
	if err != nil || !validDigest(relative) {
		return ""
	}
	return relative
}

// readWorkspaceRecord 核验记录名与工作区路径对应，并检查每个对象键。
// 镜像只能通过快照关系引用，不能直接写入锁对象列表。
func readWorkspaceRecord(dir, name string) (workspaceRecord, error) {
	var record workspaceRecord
	data, err := readRegular(dir, name)
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, err
	}
	if !filepath.IsAbs(record.Workspace) || workspaceRecordName(record.Workspace) != name {
		return record, fmt.Errorf("workspace identity differs from record name")
	}
	for _, objects := range [][]string{record.Lock, record.Pending} {
		for _, object := range objects {
			if !validObjectReference(object) || strings.HasPrefix(object, "mirrors/") {
				return record, fmt.Errorf("invalid locked object identity")
			}
		}
	}
	for mirror, snapshots := range record.Mirrors {
		if !validDigest(mirror) {
			return record, fmt.Errorf("invalid mirror identity")
		}
		for _, snapshot := range snapshots {
			if !registrySnapshotReference(snapshot) || !validObjectReference(snapshot) {
				return record, fmt.Errorf("invalid snapshot in mirror reference")
			}
		}
	}
	return record, nil
}

// validObjectReference 只接受已知类别与合法摘要组成的键，快照类键还须包含有效的仓库名。
func validObjectReference(key string) bool {
	kind, value, _ := strings.Cut(key, "/")
	switch kind {
	case "snapshots", "sparse":
		name, digest, _ := strings.Cut(value, "/")
		return isRegistryName(name) && validDigest(digest)
	case "archives", "mirrors", "ports", "port-archives", "prebuilt", "proofs", "sdk", "sources":
		return validDigest(value)
	default:
		return false
	}
}

// registrySnapshotReference 识别可与导入镜像关联的历史快照和稀疏仓库身份，
// 具体名称与摘要由调用方校验。
func registrySnapshotReference(key string) bool {
	return strings.HasPrefix(key, "snapshots/") || strings.HasPrefix(key, "sparse/")
}

// writeJSONRecord 按固定的 JSON 编码写入缓存记录。内容相同时保留原文件及修改时间，
// 避免无意义的写入。
func writeJSONRecord(dir, name string, value any) error {
	content, err := json.Marshal(value)
	if err != nil {
		return err
	}
	old, err := readRegular(dir, name)
	if err == nil && string(old) == string(content) {
		return nil
	}
	return platform.WriteFile(filepath.Join(dir, name), content, 0o600)
}
