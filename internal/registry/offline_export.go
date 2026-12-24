package registry

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/platform"
)

// offlineIndex 汇总一个已锁定仓库的快照身份和实际需要导出的版本，
// 用来生成只包含锁定依赖的索引。
type offlineIndex struct {
	reference LockRegistryReference
	versions  []Version
}

// ExportOffline 从已核验的锁定配方和直接依赖导出离线镜像。调用方应持有缓存共享租约，
// 直到发布结束。
func (s *Store) ExportOffline(ctx context.Context, destination string, references []LockRegistryReference, recipes []*Recipe, directs []*DirectPackage, confirm func() error, protected ...string) (_ string, resultErr error) {
	return s.ExportOfflineWithArtifacts(ctx, destination, references, recipes, directs, nil, confirm, protected...)
}

// ExportOfflineWithArtifacts 在导出源码的同时纳入锁定矩阵选中的预编译变体。
// 先在目标同级目录暂存并复核，再以不覆盖已有内容的方式发布目录或 ZIP。
func (s *Store) ExportOfflineWithArtifacts(ctx context.Context, destination string, references []LockRegistryReference, recipes []*Recipe, directs []*DirectPackage, artifacts []OfflineArtifact, confirm func() error, protected ...string) (_ string, resultErr error) {
	destination, err := offlineDestination(destination, append(protected, s.local, filepath.Dir(s.cache)))
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	if canonical, err := platform.CanonicalPath(parent); err != nil || !sameOfflinePath(parent, canonical) {
		return "", fmt.Errorf("offline export parent changed while opening %q", parent)
	}
	// 发布者共享同一父目录时互斥。后续保留目录句柄与身份，用于判断暂存期间路径是否被替换。
	unlock, acquired, err := platform.TryDirectoryLease(parent)
	if err != nil {
		return "", err
	}
	if !acquired {
		return "", fmt.Errorf("WORKSPACE_BUSY: another publisher is using %s", parent)
	}
	defer func() { resultErr = errors.Join(resultErr, unlock()) }()
	parentRoot, err := os.OpenRoot(parent)
	if err != nil {
		return "", err
	}
	defer parentRoot.Close()
	parentInfo, err := parentRoot.Stat(".")
	if err != nil {
		return "", err
	}

	zipped := strings.EqualFold(filepath.Ext(destination), ".zip")
	base := filepath.Base(destination)
	existing, err := parentRoot.Lstat(base)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if existing != nil && (zipped && !existing.Mode().IsRegular() || !zipped && !existing.IsDir()) {
		return "", offlineDestinationExists(destination)
	}
	stage, err := os.MkdirTemp(parent, ".cpx-mirror-")
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, removeOfflineStage(parentRoot, stage, parentInfo)) }()
	content := filepath.Join(stage, "content")
	if err := os.MkdirAll(filepath.Join(content, "registries"), 0o755); err != nil {
		return "", err
	}
	if err := s.stageOfflineMirror(ctx, content, references, recipes, directs); err != nil {
		return "", err
	}
	if err := s.stageOfflineArtifacts(ctx, content, artifacts); err != nil {
		return "", err
	}
	// 所有来源都已复制到暂存区。对实际文件树生成统一清单，目录版和 ZIP 版使用同一份文件摘要。
	layout, err := scanTree(content, false, false)
	if err != nil {
		return "", err
	}
	manifest, err := offlineManifest(layout)
	if err != nil {
		return "", err
	}
	pending := content
	if zipped {
		pending = filepath.Join(stage, "mirror.zip")
		if err := writeOfflineZIP(ctx, pending, content, layout, manifest); err != nil {
			return "", err
		}
	} else if err := platform.WriteFile(filepath.Join(content, mirrorManifestPath), manifest, 0o644); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// 由调用方在发布前再次确认输入仍然有效，然后复查父目录和原目标身份，
	// 防止把输出写到准备期间更换的路径。
	if err := confirm(); err != nil {
		return "", err
	}
	if currentParent, err := os.Lstat(parent); err != nil || !os.SameFile(parentInfo, currentParent) {
		return "", fmt.Errorf("offline export parent changed while staging %q", parent)
	}
	current, err := parentRoot.Lstat(base)
	switch {
	case err == nil:
		if existing == nil || !os.SameFile(existing, current) {
			return "", offlineDestinationExists(destination)
		}
		// 对内容完全相同的既有目标允许重复导出，其余情况一律保留原件并返回冲突。
		if err := compareOfflineMirror(destination, pending, layout, manifest, zipped); err != nil {
			return "", err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	case existing != nil:
		return "", fmt.Errorf("offline export output %q disappeared during export", destination)
	case zipped:
		if _, err := platform.PublishNewFile(pending, destination); err != nil {
			return "", err
		}
	default:
		if err := platform.PublishNewDirectory(pending, destination); err != nil {
			return "", err
		}
	}
	return destination, nil
}

// removeOfflineStage 清理本次导出创建的暂存区。
// 父目录路径失效时仍可通过已打开的目录句柄定位原暂存区。
func removeOfflineStage(root *os.Root, stage string, parentInfo os.FileInfo) error {
	// 路径可能已经指向另一个目录，清理前先核对其身份。
	parent, err := os.Lstat(filepath.Dir(stage))
	if err != nil || !os.SameFile(parentInfo, parent) {
		return root.RemoveAll(filepath.Base(stage))
	}
	return platform.RemoveAll(stage)
}

// offlineDestination 规范化输出的父目录并排除根路径、保留的暂存名称，
// 以及与工作区、缓存或仓库相互包含的路径。
func offlineDestination(destination string, protected []string) (string, error) {
	if destination == "" {
		return "", fmt.Errorf("USAGE: offline export output is empty")
	}
	destination, err := filepath.Abs(destination)
	if err != nil {
		return "", err
	}
	base := filepath.Base(destination)
	if filepath.Dir(destination) == destination || !safeComponent(base) || strings.HasPrefix(strings.ToLower(base), ".cpx-mirror-") {
		return "", fmt.Errorf("invalid offline export output %q", destination)
	}
	parent, err := canonicalOfflinePath(filepath.Dir(destination))
	if err != nil {
		return "", err
	}
	destination = filepath.Join(parent, base)
	for _, name := range protected {
		if name == "" {
			continue
		}
		name, err = filepath.Abs(name)
		if err != nil {
			return "", err
		}
		name, err = canonicalOfflinePath(name)
		if err != nil {
			return "", err
		}
		if offlinePathWithin(name, destination) || offlinePathWithin(destination, name) {
			return "", fmt.Errorf("offline export output %q overlaps protected path %s", destination, name)
		}
	}
	return destination, nil
}

// canonicalOfflinePath 从目标逐级上溯到最近的已存在路径，解析链接后再拼回尚未创建的后缀，
// 支持导出到新目录。
func canonicalOfflinePath(name string) (string, error) {
	var suffix []string
	for {
		if _, err := os.Lstat(name); err == nil {
			canonical, err := platform.CanonicalPath(name)
			if err != nil {
				return "", err
			}
			return filepath.Join(append([]string{canonical}, suffix...)...), nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(name)
		if parent == name {
			return "", fmt.Errorf("cannot resolve offline export path %q", name)
		}
		suffix = append([]string{filepath.Base(name)}, suffix...)
		name = parent
	}
}

// sameOfflinePath 以相互包含判断规范化后的路径是否相同，沿用目标平台的路径比较规则。
func sameOfflinePath(a, b string) bool {
	return offlinePathWithin(a, b) && offlinePathWithin(b, a)
}

// offlinePathWithin 通过相对路径判断 name 是否等于或位于 root 之下。
// 分隔符边界可避免把同名前缀的兄弟目录算入。
func offlinePathWithin(root, name string) bool {
	relative, err := filepath.Rel(root, name)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// offlineDestinationExists 为目标类型、身份或内容冲突给出统一错误，
// 防止导出意外覆盖其他文件。
func offlineDestinationExists(destination string) error {
	return fmt.Errorf("offline export output %q already exists with different contents", destination)
}

// ownsOfflineRecipe 校验配方是否出自当前仓库实例或它按需打开的内置稀疏仓库。
// 独立实例即便共享缓存，也不能互相代用已经认证的配方。
func (s *Store) ownsOfflineRecipe(recipe *Recipe) bool {
	if recipe == nil || recipe.snapshot == nil || recipe.snapshot.store == nil {
		return false
	}
	snapshot := recipe.snapshot
	if snapshot.store == s {
		return true
	}
	if s.seed == nil || snapshot.Name != officialRegistryName || snapshot.Kind != SparseKind {
		return false
	}
	seed, err := s.seed()
	return err == nil && snapshot.store == seed
}

// stageOfflineMirror 复核每个配方与锁定快照的关系，按对象去重复制源码和直接依赖，
// 再按仓库名和版本稳定排序生成离线索引。
func (s *Store) stageOfflineMirror(ctx context.Context, stage string, references []LockRegistryReference, recipes []*Recipe, directs []*DirectPackage) error {
	indexes := make(map[string]*offlineIndex, len(references))
	for _, reference := range references {
		if !isRegistryName(reference.Name) || !validDigest(reference.SHA256) {
			return fmt.Errorf("LOCK_INVALID: invalid registry reference %q", reference.Name)
		}
		indexes[reference.Name] = &offlineIndex{reference: reference}
	}
	objects := make(map[string]bool)
	for _, recipe := range recipes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !s.ownsOfflineRecipe(recipe) {
			return fmt.Errorf("LOCK_INVALID: missing authenticated recipe for offline export")
		}
		snapshot := recipe.snapshot
		if err := snapshot.checkRecipe(recipe); err != nil {
			return err
		}
		index := indexes[snapshot.Name]
		if index == nil || index.reference.SHA256 != snapshot.SHA256 || index.reference.Signed != snapshot.Signed {
			return fmt.Errorf("LOCK_INVALID: offline package %s differs from its registry snapshot", recipe.Version.id(snapshot.Name))
		}
		if err := snapshot.verifyMirrorSource(ctx, recipe); err != nil {
			return err
		}
		if err := s.stageOfflineRecipe(ctx, stage, recipe, objects); err != nil {
			return fmt.Errorf("%s: %w", recipe.Version.id(snapshot.Name), err)
		}
		index.versions = append(index.versions, recipe.Version)
	}
	for _, direct := range directs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if direct == nil {
			return fmt.Errorf("LOCK_INVALID: missing authenticated direct dependency for offline export")
		}
		if err := direct.ExportOffline(ctx, stage, objects); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(indexes))
	for name := range indexes {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		index := indexes[name]
		if len(index.versions) == 0 {
			return fmt.Errorf("LOCK_INVALID: registry %q has no packages in the lock closure", name)
		}
		slices.SortFunc(index.versions, compareVersions)
		current, err := json.Marshal(indexDocument{Format: 1, Name: name, Versions: index.versions})
		if err != nil {
			return err
		}
		current = append(current, '\n')
		where := filepath.Join(stage, "registries", name)
		if err := platform.WriteFile(filepath.Join(where, "index.json"), current, 0o644); err != nil {
			return err
		}
		if index.reference.Signed {
			if err := s.stageSignedOfflineIndex(ctx, stage, where, index, objects); err != nil {
				return err
			}
		}
		// 旧锁核验的是完整快照的原始字节。当前索引只列随镜像交付的配方，
		// 两者不同时还需保留可按摘要访问的原快照。
		if index.reference.Kind == "" && digestBytes(current) != index.reference.SHA256 {
			digest := index.reference.SHA256
			original, err := readRegular(s.snapshotPath(name, digest), "index.json")
			if err != nil {
				return err
			}
			if _, err := s.parseSnapshot(name, digest, original); err != nil {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: %w", err)
			}
			if err := platform.WriteFile(filepath.Join(where, "snapshots", digest+".json"), original, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

// stageSignedOfflineIndex 暂存配置、包索引和配方的签名证据，
// 拒绝同一包的不同版本引用互相冲突的索引证据。
func (s *Store) stageSignedOfflineIndex(ctx context.Context, stage, where string, index *offlineIndex, staged map[string]bool) error {
	signed := signedMirrorIndex{Format: 1, Config: index.reference.SHA256, Packages: make(map[string]string)}
	if err := s.stageSignatureProof(ctx, stage, signed.Config, staged); err != nil {
		return err
	}
	for _, version := range index.versions {
		if prior, exists := signed.Packages[version.Name]; exists && prior != version.IndexProofSHA256 {
			return fmt.Errorf("LOCK_INVALID: conflicting index proofs for %s/%s", index.reference.Name, version.Name)
		}
		signed.Packages[version.Name] = version.IndexProofSHA256
		for _, digest := range []string{version.IndexProofSHA256, version.PortProofSHA256} {
			if err := s.stageSignatureProof(ctx, stage, digest, staged); err != nil {
				return err
			}
		}
	}
	body, err := json.Marshal(signed)
	if err != nil {
		return err
	}
	return platform.WriteFile(filepath.Join(where, "signed.json"), append(body, '\n'), 0o644)
}

// stageOfflineRecipe 复制配方树和归档或逐文件源码。复制后再次核验配方树，
// 只有通过校验的对象才登记为已复制。
func (s *Store) stageOfflineRecipe(ctx context.Context, stage string, recipe *Recipe, copied map[string]bool) error {
	version := recipe.Version
	port := filepath.Join("ports", version.PortTreeSHA256)
	if !copied[port] {
		src, err := os.OpenRoot(filepath.Join(s.cache, port))
		if err != nil {
			return err
		}
		destination := filepath.Join(stage, port)
		if err := os.MkdirAll(destination, 0o755); err != nil {
			src.Close()
			return err
		}
		if err := errors.Join(copyPort(src.FS(), destination), src.Close()); err != nil {
			return err
		}
		if _, _, _, err := readPortTree(destination, version); err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: copied recipe: %w", err)
		}
		copied[port] = true
	}
	digests := make([]string, 0, max(1, len(recipe.sourceFiles)))
	if version.ArchiveSHA256 != "" {
		digests = append(digests, version.ArchiveSHA256)
	}
	for _, file := range recipe.sourceFiles {
		digests = append(digests, file.SHA256)
	}
	for _, digest := range digests {
		if err := ctx.Err(); err != nil {
			return err
		}
		archive := filepath.Join("archives", digest)
		if copied[archive] {
			continue
		}
		source := filepath.Join(s.cache, archive, "archive")
		destination := filepath.Join(stage, archive)
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return err
		}
		if err := copyOfflineSource(ctx, source, destination, digest, version.SourceKind == "files"); err != nil {
			return err
		}
		copied[archive] = true
	}
	return nil
}

// copyOfflineSource 流式复制并核对源码的长度与 SHA-256。
// raw 区分可为空的单文件输入与必须有内容的归档。
func copyOfflineSource(ctx context.Context, source, destination, digest string, raw bool) error {
	in, err := openRegular(filepath.Dir(source), filepath.Base(source))
	if err != nil {
		return err
	}
	defer in.Close()
	size, err := sourceObjectSize(in, raw)
	if err != nil {
		return err
	}
	limited := &io.LimitedReader{R: contextReader{ctx, in}, N: size + 1}
	hash := sha256.New()
	if err := copyRegular(io.TeeReader(limited, hash), destination, 0o644); err != nil {
		return err
	}
	if limited.N != 1 || fmt.Sprintf("%x", hash.Sum(nil)) != digest {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: copied source object differs from SHA-256 %s", digest)
	}
	return nil
}

// offlineManifest 按稳定路径顺序检查镜像布局并编码普通文件清单，
// 使同一目录树得到相同的清单字节。
func offlineManifest(layout tree) ([]byte, error) {
	files := make([]mirrorManifestFile, 0, len(layout))
	for _, name := range layout.names() {
		entry := layout[name]
		if !validMirrorPath(name, entry.Kind == directoryEntry) {
			return nil, fmt.Errorf("invalid offline mirror path %q", name)
		}
		if entry.Kind == fileEntry {
			files = append(files, mirrorManifestFile{Path: name, SHA256: entry.SHA256})
		}
	}
	data, err := json.Marshal(mirrorManifestDocument{Format: 1, Files: files})
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// writeOfflineZIP 先写清单，再按固定顺序写目录和文件。关闭写入器后重读 ZIP，
// 用导入端的限制检查索引、布局与清单。
func writeOfflineZIP(ctx context.Context, destination, content string, layout tree, manifest []byte) (err error) {
	if len(layout)+1 > mirrorZIPMaxEntries || len(manifest) > mirrorZIPMaxManifest {
		return fmt.Errorf("offline mirror exceeds ZIP metadata limits")
	}
	out, err := os.OpenFile(destination, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	writer := zip.NewWriter(out)
	entry, err := writer.CreateHeader(offlineZIPHeader(mirrorManifestPath, 0o644))
	if err != nil {
		return err
	}
	_, err = entry.Write(manifest)
	if err != nil {
		return err
	}
	total := int64(len(manifest))
	for _, name := range layout.names() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(name) > mirrorZIPMaxPath || strings.Count(name, "/") >= mirrorZIPMaxDepth {
			return fmt.Errorf("offline ZIP path exceeds its limits: %q", name)
		}
		item := layout[name]
		if item.Kind == directoryEntry {
			if _, err := writer.CreateHeader(offlineZIPHeader(name+"/", fs.ModeDir|0o755)); err != nil {
				return err
			}
			continue
		}
		entry, err := writer.CreateHeader(offlineZIPHeader(name, fileMode(item)))
		if err != nil {
			return err
		}
		size, err := zipOfflineFile(ctx, content, name, item.SHA256, entry, int64(mirrorZIPMaxInput)-total)
		if err != nil {
			return err
		}
		total += size
	}
	if err := writer.Close(); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	info, err := out.Stat()
	if err != nil {
		return err
	}
	if info.Size() > mirrorZIPMaxInput {
		return fmt.Errorf("offline mirror exceeds ZIP input size limit")
	}
	// 最终文件还包含局部头和中央目录。按实际文件大小重开索引，
	// 确认交付的归档能通过读取端的元数据检查。
	input := &mirrorZIPReader{source: out, budget: mirrorZIPMaxIndex, bounded: true}
	reader, err := openMirrorIndex(input, info.Size())
	if err != nil {
		return err
	}
	written, err := mirrorLayout(reader.File, info.Size())
	if err != nil {
		return err
	}
	input.bounded = false
	_, err = readMirrorManifest(mirrorManifestMember(reader.File), written)
	return err
}

// offlineZIPHeader 为镜像成员固定时间和文件模式，消除本机修改时间对 ZIP 字节的影响。
func offlineZIPHeader(name string, mode fs.FileMode) *zip.FileHeader {
	// 已压缩的源码直接存储，重复度高的配方也不会因二次压缩触发导入端的压缩比限制。
	header := &zip.FileHeader{Name: name, Method: zip.Store, ModifiedDate: 33}
	header.SetMode(mode)
	return header
}

// zipOfflineFile 受单文件和剩余总量双重限制，将暂存文件写入 ZIP 并复核长度与摘要，
// 检测扫描后发生的改动。
func zipOfflineFile(ctx context.Context, root, name, expected string, dest io.Writer, remaining int64) (int64, error) {
	in, err := openRegular(root, filepath.FromSlash(name))
	if err != nil {
		return 0, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return 0, err
	}
	if info.Size() > min(int64(mirrorZIPMaxMember), remaining) {
		return 0, fmt.Errorf("offline ZIP exceeds its size limit at %q", name)
	}
	hash := sha256.New()
	reader := &io.LimitedReader{R: contextReader{ctx, in}, N: info.Size() + 1}
	count, err := io.Copy(io.MultiWriter(dest, hash), reader)
	if err != nil {
		return 0, err
	}
	if count != info.Size() || fmt.Sprintf("%x", hash.Sum(nil)) != expected {
		return 0, fmt.Errorf("ARTIFACT_UNTRUSTED: staged mirror file changed: %q", name)
	}
	return count, nil
}

// compareOfflineMirror 判断能否复用已有输出。目录须具有相同的清单和完整树摘要，
// ZIP 须具有相同的长度与整包摘要。
func compareOfflineMirror(existing, pending string, layout tree, manifest []byte, zipped bool) error {
	if !zipped {
		record, err := openRegular(existing, mirrorManifestPath)
		if err != nil {
			return offlineDestinationExists(existing)
		}
		data, err := io.ReadAll(io.LimitReader(record, int64(len(manifest))+1))
		closeErr := record.Close()
		if err != nil || closeErr != nil || !bytes.Equal(data, manifest) {
			return offlineDestinationExists(existing)
		}
		before, err := scanTree(existing, false, false)
		layout[mirrorManifestPath] = treeEntry{Kind: fileEntry, SHA256: digestBytes(manifest)}
		if err != nil || treeDigest(before) != treeDigest(layout) {
			return offlineDestinationExists(existing)
		}
		return nil
	}
	previous, err := openRegular(filepath.Dir(existing), filepath.Base(existing))
	if err != nil {
		return err
	}
	defer previous.Close()
	next, err := os.Open(pending)
	if err != nil {
		return err
	}
	defer next.Close()
	left, err := previous.Stat()
	if err != nil {
		return err
	}
	right, err := next.Stat()
	if err != nil {
		return err
	}
	if left.Size() != right.Size() {
		return offlineDestinationExists(existing)
	}
	oldDigest, err := hashFile(previous)
	if err != nil {
		return err
	}
	newDigest, err := hashFile(next)
	if err != nil {
		return err
	}
	if oldDigest != newDigest {
		return offlineDestinationExists(existing)
	}
	return nil
}
