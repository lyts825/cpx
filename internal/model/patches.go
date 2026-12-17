package model

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// MaxPatchBytes 限制单份补丁的读取量。打开前检查文件大小，读取时再限制流长度。
const MaxPatchBytes = 16 << 20

// Patch 以工作区相对路径定位补丁，以摘要固定允许应用的具体内容。
type Patch struct {
	Path   string `toml:"path"`
	SHA256 string `toml:"sha256"`
}

// SourcePatches 记录已核对的补丁顺序、可选覆盖目录和修改前后的树摘要，供锁文件重放时复核。
type SourcePatches struct {
	SHA256              []string
	OverlaySHA256       string `json:",omitempty"`
	OriginalTreeSHA256  string
	EffectiveTreeSHA256 string
}

// validateWorkspacePatches 按注册表和包名定位补丁列表，
// 保持声明顺序并就地统一摘要的大小写。
func validateWorkspacePatches(patches map[string][]Patch) error {
	for _, name := range sortedKeys(patches) {
		registry, pkg, ok := strings.Cut(name, "/")
		if !ok || !ValidName(registry) || !ValidName(pkg) {
			return fmt.Errorf("patches.%q: expected a registry/name package", name)
		}
		entries := patches[name]
		if len(entries) == 0 {
			return fmt.Errorf("patches.%q: declare at least one patch", name)
		}
		for i, entry := range entries {
			if err := validatePatch(entry); err != nil {
				return fmt.Errorf("patches.%q[%d]: %w", name, i, err)
			}
			entries[i].SHA256 = strings.ToLower(entry.SHA256)
		}
	}
	return nil
}

// validatePatch 检查补丁使用规范的工作区相对路径，并要求显式提供完整摘要。
func validatePatch(patch Patch) error {
	if err := validatePath(patch.Path, false, false); err != nil {
		return err
	}
	if patch.Path == "." || path.Clean(patch.Path) != patch.Path {
		return fmt.Errorf("patch path %q must be a normalized workspace-relative path", patch.Path)
	}
	if !validDigest(patch.SHA256) {
		return fmt.Errorf("patch.sha256 must contain 64 hexadecimal digits")
	}
	return nil
}

// validateRecipePatches 校验已发布配方中的补丁摘要及结果树摘要。即使没有补丁列表，
// 覆盖目录也可能改变源码树，所以允许单独给出结果树摘要。
func validateRecipePatches(source *Source) error {
	// 覆盖目录是否存在，还要由注册表在验证配方目录后确认。
	if (len(source.Patches) != 0 || source.PatchedTreeSHA256 != "") && !validDigest(source.PatchedTreeSHA256) {
		return fmt.Errorf("source.patched-tree-sha256 must contain 64 hexadecimal digits for recipe edits")
	}
	source.PatchedTreeSHA256 = strings.ToLower(source.PatchedTreeSHA256)
	for i, patch := range source.Patches {
		if !validDigest(patch) {
			return fmt.Errorf("source.patches[%d] must be a SHA-256 digest", i)
		}
		source.Patches[i] = strings.ToLower(patch)
	}
	return nil
}

// ReadWorkspacePatch 在工作区根句柄下逐层打开路径，拒绝符号链接和打开期间被替换的文件。
// 只返回大小符合限制且内容摘要匹配的补丁。
func ReadWorkspacePatch(root string, patch Patch) ([]byte, error) {
	if err := validatePatch(patch); err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	// 闭包在退出时读取最新的 dir。每前进一步立即关闭上一级，避免深路径占用过多句柄。
	defer func() { dir.Close() }()
	parts := strings.Split(patch.Path, "/")
	for _, name := range parts[:len(parts)-1] {
		local, err := openPatchDirectory(dir, name)
		if err != nil {
			return nil, err
		}
		dir.Close()
		dir = local
	}
	name := parts[len(parts)-1]
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxPatchBytes {
		return nil, fmt.Errorf("patch %q must be an ordinary file of at most %d bytes", patch.Path, MaxPatchBytes)
	}
	file, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("patch %q changed while opening", patch.Path)
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxPatchBytes+1))
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	actual := hex.EncodeToString(digest[:])
	if len(data) > MaxPatchBytes || actual != strings.ToLower(patch.SHA256) {
		return nil, fmt.Errorf("patch %q does not match SHA-256 %s (read %s)", patch.Path, patch.SHA256, actual)
	}
	return data, nil
}

// openPatchDirectory 相对已验证的父目录打开下一级，比较打开前后的目录身份，
// 失败时由本层关闭新句柄。
func openPatchDirectory(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode().Type() != os.ModeDir {
		return nil, fmt.Errorf("patch directory %q must be an ordinary directory", name)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		child.Close()
		return nil, fmt.Errorf("patch directory %q changed while opening", name)
	}
	return child, nil
}
