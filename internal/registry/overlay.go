package registry

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// overlayBudget 累计配方覆盖层的条目数和文件字节数，避免单个覆盖层耗用整个解包预算。
type overlayBudget struct {
	entries int
	bytes   int64
}

// record 识别顶层 overlay 目录，校验名称大小写和相对路径，登记其下的条目。
// 返回值指示是否还要对文件内容计量。
func (b *overlayBudget) record(name string, directory bool) (bool, error) {
	prefix, relative, _ := strings.Cut(name, "/")
	if foldPath(prefix) != foldPath(overlayDirectory) {
		return false, nil
	}
	if prefix != overlayDirectory || relative == "" && !directory {
		return false, fmt.Errorf("recipe overlay must be a directory named %q", overlayDirectory)
	}
	if relative != "" {
		if !validOverlayPath(relative) {
			return false, fmt.Errorf("unsafe recipe overlay path %q", relative)
		}
		b.entries++
		if b.entries > maxSourceArchiveEntries {
			return false, fmt.Errorf("recipe overlay exceeds %d entries", maxSourceArchiveEntries)
		}
	}
	return !directory, nil
}

// limit 在剩余额度内登记文件大小，并额外留一个探测字节，便于调用方发现读取期间文件变长。
func (b *overlayBudget) limit(name string, file io.Reader, size int64) (*io.LimitedReader, error) {
	if size < 0 || size > int64(maxOverlayBytes)-b.bytes {
		return nil, fmt.Errorf("recipe overlay exceeds %d bytes at %q", maxOverlayBytes, name)
	}
	b.bytes += size
	return &io.LimitedReader{R: file, N: size + 1}, nil
}

// 配方只能从固定目录向源码树覆盖内容，所有覆盖文件共用总字节上限。
const (
	overlayDirectory = "overlay"
	maxOverlayBytes  = 64 << 20
)

// validOverlayPath 在通用可移植路径约束上进一步限制覆盖项的长度和层级。
func validOverlayPath(name string) bool {
	return len(name) <= 1024 && strings.Count(name, "/") < 64 && portablePath(name)
}

// OverlaySHA256 返回已核实覆盖层自身的树摘要，缺少覆盖内容时为空。
// 该值与修改后的整棵源码树摘要分开记录。
func (r *Recipe) OverlaySHA256() string { return r.overlaySHA256 }

// recipeOverlay 提取覆盖层并核对最终树摘要声明。存在覆盖内容时必须固定修改后摘要，
// 没有覆盖或补丁时不能单独声明该摘要。
func recipeOverlay(entries tree, patchedTree string, patchCount int) (tree, string, error) {
	overlay, err := collectRecipeOverlay(entries)
	if err != nil {
		return nil, "", err
	}
	if len(overlay) == 0 {
		if patchCount == 0 && patchedTree != "" {
			return nil, "", fmt.Errorf("source.patched-tree-sha256 requires an overlay or recipe patches")
		}
		return nil, "", nil
	}
	if !validDigest(patchedTree) {
		return nil, "", fmt.Errorf("source.patched-tree-sha256 is required for a recipe overlay")
	}
	return overlay, treeDigest(overlay), nil
}

// collectRecipeOverlay 剥离 overlay 前缀形成以源码根为基准的相对路径表。
// 只接受可移植目录和常规文件，拒绝大小写变体或链接。
func collectRecipeOverlay(entries tree) (tree, error) {
	var overlay tree
	for _, name := range entries.names() {
		first, relative, _ := strings.Cut(name, "/")
		if foldPath(first) != foldPath(overlayDirectory) {
			continue
		}
		if first != overlayDirectory {
			return nil, fmt.Errorf("recipe overlay must use the exact directory name %q", overlayDirectory)
		}
		entry := entries[name]
		if relative == "" {
			if entry.Kind != directoryEntry {
				return nil, fmt.Errorf("recipe overlay %q must be a directory", name)
			}
			continue
		}
		if !validOverlayPath(relative) || entry.Kind != directoryEntry && entry.Kind != fileEntry {
			return nil, fmt.Errorf("invalid recipe overlay entry %q: expected a portable regular file or directory", name)
		}
		if overlay == nil {
			overlay = make(tree)
		}
		if len(overlay) >= maxSourceArchiveEntries {
			return nil, fmt.Errorf("recipe overlay exceeds %d entries", maxSourceArchiveEntries)
		}
		overlay[relative] = entry
	}
	return overlay, nil
}

// computePatchedTree 在逻辑目录树上模拟配方改动并计算结果摘要，供发布或离线核验时比对。
func computePatchedTree(base string, logical tree, recipeDir string, overlay tree, patches []verifiedPatch) (string, error) {
	return inspectPatchedTree(base, logical, recipeDir, overlay, patches, nil)
}

// inspectPatchedTree 处理覆盖与补丁，并让可选回调检查最终的逻辑视图。
// 没有改动时仍可检查原始源码，返回空摘要表示没有单独的修改后版本。
func inspectPatchedTree(base string, logical tree, recipeDir string, overlay tree, patches []verifiedPatch, inspect func(*sourceEdits) error) (string, error) {
	if len(overlay)+len(patches) == 0 {
		if inspect != nil {
			return "", inspect(newSourceEdits(base, logical))
		}
		return "", nil
	}
	edit := newSourceEdits(base, logical)
	digest, resolved, err := edit.applyRecipeEdits(recipeDir, overlay, patches)
	if err != nil {
		return "", err
	}
	if len(overlay) != 0 {
		if err := edit.checkOverlayOutput(resolved); err != nil {
			return "", fmt.Errorf("ARTIFACT_UNTRUSTED: overlaid source tree: %w", err)
		}
	}
	if inspect != nil {
		return digest, inspect(edit)
	}
	return digest, nil
}

// applyRecipeEdits 按先覆盖文件、再按序应用配方补丁的规则修改逻辑树，
// 重新解析链接后返回树摘要及每个链接的最终目标。
func (edit *sourceEdits) applyRecipeEdits(recipeDir string, overlay tree, patches []verifiedPatch) (string, map[string]string, error) {
	if err := edit.applyOverlay(recipeDir, overlay); err != nil {
		return "", nil, fmt.Errorf("ARTIFACT_UNTRUSTED: apply recipe overlay: %w", err)
	}
	if err := edit.applyPatches(patches); err != nil {
		return "", nil, err
	}
	resolved, err := edit.logical.resolveLinks()
	if err != nil {
		return "", nil, fmt.Errorf("ARTIFACT_UNTRUSTED: recipe edits produced an invalid source link: %w", err)
	}
	return treeDigest(edit.logical), resolved, nil
}

// checkOverlayOutput 汇总已修改文件的内存大小与未改文件的实际长度，
// 按解包输出预算检查完整结果。
func (edit *sourceEdits) checkOverlayOutput(resolved map[string]string) error {
	var output extractor
	fileSizes := make(map[string]int64)
	for _, name := range edit.logical.names() {
		if edit.logical[name].Kind != fileEntry {
			continue
		}
		data, changed := edit.changed[name]
		size := int64(len(data))
		if !changed {
			info, err := os.Lstat(filepath.Join(edit.base, filepath.FromSlash(name)))
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("original source path %q is no longer an ordinary file", name)
			}
			size = info.Size()
		}
		if err := output.chargeOutput(name, size); err != nil {
			return err
		}
		fileSizes[name] = size
	}
	// Windows 会把源码链接物化为普通目录和文件，副本增加的文件字节也需计入总量。
	if runtime.GOOS == "windows" && len(resolved) != 0 {
		_, copies, err := edit.logical.copyLayout(resolved)
		if err != nil {
			return err
		}
		for name, original := range copies {
			if err := output.chargeOutput(name, fileSizes[original]); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyOverlay 按稳定路径顺序合并覆盖层。允许新增和同类型替换，禁止文件与目录互换。
// 实际读取时重新核对每个文件的摘要。
func (edit *sourceEdits) applyOverlay(recipeDir string, overlay tree) error {
	remaining := int64(maxOverlayBytes)
	for _, name := range overlay.names() {
		entry := overlay[name]
		if err := edit.validateParents(name, true); err != nil {
			return err
		}
		if err := checkPath(edit.names, name); err != nil {
			return err
		}
		previous, exists := edit.logical[name]
		if exists && previous.Kind != entry.Kind {
			return fmt.Errorf("overlay entry %q conflicts with an existing source file type", name)
		}
		if !exists && len(edit.logical) >= maxSourceArchiveEntries {
			return fmt.Errorf("overlaid tree exceeds %d entries", maxSourceArchiveEntries)
		}
		if entry.Kind == fileEntry {
			file := filepath.Join(overlayDirectory, filepath.FromSlash(name))
			data, err := boundedPatchFile(recipeDir, file, remaining)
			if err != nil {
				return fmt.Errorf("read overlay file %q: %w", name, err)
			}
			if digestBytes(data) != entry.SHA256 {
				return fmt.Errorf("overlay file %q changed after recipe verification", name)
			}
			remaining -= int64(len(data))
			edit.changed[name] = data
			edit.size += len(data)
		}
		edit.logical[name] = entry
	}
	return nil
}
