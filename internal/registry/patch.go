package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"

	"kaede/internal/model"
)

// 补丁数量、输入文本和保留在内存中的修改结果分别计量，配方补丁与工作区补丁共用一组上限。
const (
	maxPatchSeries = 128
	maxPatchInput  = 64 << 20
	maxPatchOutput = 256 << 20
)

// Patch 复用工程模型中声明的补丁路径和摘要，读取时以所属工作区为根。
type Patch = model.Patch

// verifiedPatch 保存已通过来源与摘要检查的补丁字节，name 用来定位应用失败的具体补丁。
type verifiedPatch struct {
	name string
	data []byte
}

// checkRecipe 检查配方确实由当前快照加载，且对外暴露的版本记录没有被替换。
func (s *Snapshot) checkRecipe(recipe *Recipe) error {
	if recipe == nil || recipe.snapshot != s || recipe.version != recipe.Version {
		return fmt.Errorf("recipe does not belong to registry snapshot %s", s.SHA256)
	}
	return nil
}

// VerifyRecipePatches 按配方声明顺序读取并验证补丁内容，不打开源码归档，也不尝试应用补丁。
func (s *Snapshot) VerifyRecipePatches(recipe *Recipe) error {
	if err := s.checkRecipe(recipe); err != nil {
		return err
	}
	_, err := s.readPatches(recipe, "", nil)
	return err
}

// readPatches 先读取按摘要命名的配方补丁，再追加工作区补丁。保留两组内部的声明顺序，
// 区分本地文件缺失与内容不可信。
func (s *Snapshot) readPatches(recipe *Recipe, workspaceRoot string, workspace []Patch) ([]verifiedPatch, error) {
	if len(recipe.patches)+len(workspace) > maxPatchSeries {
		return nil, fmt.Errorf("source requires more than %d patches", maxPatchSeries)
	}
	cached := filepath.Join(s.store.cache, "ports", recipe.version.PortTreeSHA256)
	patches := make([]verifiedPatch, 0, len(recipe.patches)+len(workspace))
	total := 0
	add := func(name string, data []byte) error {
		if len(data) == 0 || len(data) > maxPatchInput-total {
			return fmt.Errorf("empty patch or patch series exceeds %d bytes: %s", maxPatchInput, name)
		}
		total += len(data)
		patches = append(patches, verifiedPatch{name: name, data: data})
		return nil
	}
	for _, digest := range recipe.patches {
		name := "patches/" + digest + ".patch"
		data, err := model.ReadWorkspacePatch(cached, Patch{Path: name, SHA256: digest})
		if err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: recipe patch SHA-256 %s: %w", digest, err)
		}
		if err := add("recipe patch "+digest, data); err != nil {
			return nil, err
		}
	}
	for _, patch := range workspace {
		if workspaceRoot == "" || !portablePatchPath(patch.Path) {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid workspace patch path %q", patch.Path)
		}
		data, err := model.ReadWorkspacePatch(workspaceRoot, patch)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: workspace patch %q (SHA-256 %s): %w", patch.Path, patch.SHA256, err)
			}
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: workspace patch %q: %w", patch.Path, err)
		}
		if err := add("workspace patch "+patch.Path+" ("+patch.SHA256+")", data); err != nil {
			return nil, err
		}
	}
	return patches, nil
}

// boundedPatchFile 从受限根内读取常规文件。先按文件元数据预检大小，再限制实际读取量，
// 防止检查后增长的文件突破预算。
func boundedPatchFile(root, name string, maximum int64) ([]byte, error) {
	file, err := openRegular(root, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maximum {
		return nil, fmt.Errorf("file %q exceeds %d bytes", name, maximum)
	}
	data, err := io.ReadAll(io.LimitReader(file, maximum+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maximum {
		return nil, fmt.Errorf("file %q exceeds %d bytes", name, maximum)
	}
	return data, nil
}

// MaterializePatched 在已认证的基础源码上依次应用配方覆盖、配方补丁和工作区补丁。
// 重放时以 expectedEffective 核对最终目录树，返回构建可用路径与实际有效摘要。
func (s *Snapshot) MaterializePatched(recipe *Recipe, workspaceRoot string, workspace []Patch, expectedEffective string, hold func(func() error)) (sourceDir, effectiveSHA256 string, err error) {
	if err := s.checkRecipe(recipe); err != nil {
		return "", "", err
	}
	version := recipe.version
	id := version.id(s.Name)
	if expectedEffective != "" && !validDigest(expectedEffective) {
		return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: invalid locked source tree digest for %s", id)
	}
	// 没有任何改动时，锁定的有效摘要必须等于基础树摘要，直接复用原有封存对象。
	if len(recipe.overlay)+len(recipe.patches)+len(workspace) == 0 {
		if expectedEffective != "" && expectedEffective != version.SourceTreeSHA256 {
			return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: unexpected effective source tree SHA-256 for %s", id)
		}
		dir, err := s.materializeBase(recipe, hold)
		if err != nil {
			return "", "", err
		}
		return dir, version.SourceTreeSHA256, nil
	}
	patches, err := s.readPatches(recipe, workspaceRoot, workspace)
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", id, err)
	}
	base, err := s.materializeBase(recipe, nil)
	if err != nil {
		return "", "", err
	}
	metadata, err := readRegular(filepath.Dir(base), "tree.json")
	if err != nil {
		return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: read original source tree: %w", id, err)
	}
	logical, err := decodeSourceTree(metadata, version.SourceTreeSHA256)
	if err != nil {
		return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", id, err)
	}
	editor := newSourceEdits(base, logical)
	// 配方发布者固定的是应用工作区补丁之前的中间结果。先单独核对这一层，
	// 避免后续修改掩盖配方不一致。
	if len(recipe.overlay)+len(recipe.patches) != 0 {
		recipeDir := filepath.Join(s.store.cache, "ports", version.PortTreeSHA256)
		actual, _, err := editor.applyRecipeEdits(recipeDir, recipe.overlay, patches[:len(recipe.patches)])
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", id, err)
		}
		if actual != recipe.patchedTree {
			return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: recipe patched tree SHA-256 mismatch: expected %s, got %s", id, recipe.patchedTree, actual)
		}
	}
	if err := editor.applyPatches(patches[len(recipe.patches):]); err != nil {
		return "", "", fmt.Errorf("%s: %w", id, err)
	}
	// 工作区修改完成后的摘要才是构建与锁文件使用的身份，派生对象单独缓存，不改动基础源码。
	effective := treeDigest(logical)
	if expectedEffective != "" && effective != expectedEffective {
		return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: locked effective source tree SHA-256 mismatch: expected %s, got %s", id, expectedEffective, effective)
	}
	dir, err := s.store.cacheSource(id, effective, hold, func(stage string) error {
		return editor.writeTree(stage, effective)
	})
	if err != nil {
		return "", "", err
	}
	return dir, effective, nil
}

// sourceEdits 在内存中维护源码修改视图。logical 保存当前目录与摘要，
// changed 只保留新增或改写的文件内容，其余按需从 base 读取。
type sourceEdits struct {
	base    string
	logical tree
	names   map[string]string
	changed map[string][]byte
	size    int
}

// newSourceEdits 接管传入的逻辑树并预建大小写折叠索引，后续编辑会原地更新这份树。
func newSourceEdits(base string, logical tree) *sourceEdits {
	names := make(map[string]string, len(logical))
	for name := range logical {
		names[foldPath(name)] = name
	}
	return &sourceEdits{base: base, logical: logical, changed: make(map[string][]byte), names: names}
}

// applyPatches 逐份应用已验证的补丁，后一份以此前的修改结果为基准。失败时附带补丁来源。
func (edit *sourceEdits) applyPatches(patches []verifiedPatch) error {
	for _, patch := range patches {
		if err := edit.apply(patch.data); err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: apply %s: %w", patch.name, err)
		}
	}
	return nil
}

// apply 解析单份补丁中的文件差异，同一路径及其大小写变体在这一份补丁中只能出现一次。
func (edit *sourceEdits) apply(data []byte) error {
	parser := patchParser{rest: data}
	seen := make(map[string]bool)
	for len(parser.rest) != 0 {
		diff, err := parser.nextFile()
		if err != nil {
			return err
		}
		key := foldPath(diff.name)
		if seen[key] {
			return fmt.Errorf("duplicate patch file %q", diff.name)
		}
		seen[key] = true
		if err := edit.applyFile(diff); err != nil {
			return err
		}
	}
	return nil
}

// applyFile 根据新增、修改或删除检查路径和原始模式。优先使用已有修改内容，
// 首次读取原文件时重新校验摘要，再应用差异并更新逻辑树。
func (edit *sourceEdits) applyFile(diff fileDiff) error {
	if err := edit.validateParents(diff.name, diff.add); err != nil {
		return err
	}
	entry, exists := edit.logical[diff.name]
	current, modified := edit.changed[diff.name]
	if diff.add {
		if exists {
			return fmt.Errorf("new patch file %q already exists", diff.name)
		}
		if err := checkPath(edit.names, diff.name); err != nil {
			return err
		}
		entry = treeEntry{Kind: fileEntry, Executable: diff.executable}
	} else {
		if !exists || entry.Kind != fileEntry {
			return fmt.Errorf("patch path %q is not an ordinary source file", diff.name)
		}
		if diff.gitMode != "" && entry.Executable != (diff.gitMode == "100755") {
			return fmt.Errorf("patch mode differs from source at %q", diff.name)
		}
		if !modified {
			var err error
			current, err = boundedPatchFile(edit.base, filepath.FromSlash(diff.name), maxPatchedFileBytes)
			if err != nil {
				return err
			}
			if digestBytes(current) != entry.SHA256 {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: original source file %q changed while applying the patch", diff.name)
			}
		}
	}
	after, err := applyDiff(current, diff)
	if err != nil {
		return err
	}
	// 同一文件可能被不同补丁反复修改。先扣除上一版占用的内存，只对当前仍保留的内容计费。
	edit.size -= len(edit.changed[diff.name])
	if diff.remove {
		delete(edit.changed, diff.name)
		delete(edit.logical, diff.name)
		delete(edit.names, foldPath(diff.name))
		return nil
	}
	if len(after) > maxPatchOutput-edit.size {
		return fmt.Errorf("patched contents exceed %d bytes", maxPatchOutput)
	}
	if !exists && len(edit.logical) >= maxSourceArchiveEntries {
		return fmt.Errorf("patched tree exceeds %d entries", maxSourceArchiveEntries)
	}
	edit.size += len(after)
	entry.SHA256 = digestBytes(after)
	edit.logical[diff.name] = entry
	edit.changed[diff.name] = after
	return nil
}

// validateParents 递归核对父目录，只有新增文件时才允许补建缺失的层级。
// 新目录也受路径冲突和总条目数约束。
func (edit *sourceEdits) validateParents(name string, newFile bool) error {
	parent := path.Dir(name)
	if parent == "." {
		return nil
	}
	if existing, found := edit.logical[parent]; found {
		if existing.Kind != directoryEntry {
			return fmt.Errorf("patch path %q has a nondirectory parent %q", name, parent)
		}
		return nil
	}
	if !newFile {
		return fmt.Errorf("missing patch directory %q", parent)
	}
	if err := edit.validateParents(parent, true); err != nil {
		return err
	}
	if err := checkPath(edit.names, parent); err != nil {
		return err
	}
	if len(edit.logical) >= maxSourceArchiveEntries {
		return fmt.Errorf("patched tree exceeds %d entries", maxSourceArchiveEntries)
	}
	edit.logical[parent] = treeEntry{Kind: directoryEntry}
	return nil
}

// writeTree 将内存改动和未修改文件组合成全新的暂存树，按解包规则检查名称、大小与链接，
// 最后保存对应的逻辑清单。
func (edit *sourceEdits) writeTree(stage, expected string) error {
	x := extractor{directory: filepath.Join(stage, "tree"), entries: make(tree, len(edit.logical)), names: make(map[string]string)}
	if err := os.Mkdir(x.directory, 0o755); err != nil {
		return err
	}
	for _, name := range edit.logical.names() {
		entry := edit.logical[name]
		if err := x.reserve(name, entry); err != nil {
			return err
		}
		if entry.Kind == fileEntry {
			if data, ok := edit.changed[name]; ok {
				if err := x.chargeOutput(name, int64(len(data))); err != nil {
					return err
				}
				if err := copyRegular(bytes.NewReader(data), x.path(name), fileMode(entry)); err != nil {
					return err
				}
			} else if err := edit.copyOriginal(&x, name, entry); err != nil {
				return err
			}
		}
	}
	if err := x.materializeLinks(expected); err != nil {
		return err
	}
	data, err := json.Marshal(x.entries)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, "tree.json"), data, 0o644)
}

// copyOriginal 从只读基础树复制未修改的文件，按其大小占用本轮输出额度。
func (edit *sourceEdits) copyOriginal(x *extractor, name string, entry treeEntry) error {
	input, err := openRegular(edit.base, filepath.FromSlash(name))
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	if err := x.chargeOutput(name, info.Size()); err != nil {
		return err
	}
	// 即使原来两个路径互为硬链接，也要分别创建独立文件。暂存树核验时还会重新计算副本摘要。
	return copyRegular(io.LimitReader(input, info.Size()), x.path(name), fileMode(entry))
}
