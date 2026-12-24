package registry

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// DirectRequest 描述按 URL 与原始摘要指定的直接依赖。
// Port 非空时相对 Directory 选择工作区中的配方文件或目录。
type DirectRequest struct {
	Name, URL, SHA256, Port, Directory string
}

// DirectPin 记录直接依赖重放所需的归档与源码身份。内嵌清单和外置配方使用不同的摘要字段，
// 剥离目录的层数也必须固定。
type DirectPin struct {
	ArchiveSHA256, SourceTreeSHA256, PortTreeSHA256  string
	ManifestSHA256, PatchedTreeSHA256, OverlaySHA256 string
	StripComponents                                  int
}

// DirectPackage 表示从已核实的归档与所选清单推导出的依赖。
// 保留私有的固定记录和原始归档位置，以便后续构建或导出重新验证。
type DirectPackage struct {
	Manifest *model.Manifest
	Pin      DirectPin
	Version  string
	Revision int
	Dir      string
	PortRoot string

	store   *Store
	name    string
	pin     DirectPin
	archive string
	recipe  *Recipe

	portDirectory string
	portLocation  string
	portMissing   bool
}

// ResolveDirect 无需仓库索引即可解析直接依赖。
// 重放锁文件时还要证明原始字节、所选清单、剥离规则与逻辑树都符合先前记录。
func (s *Store) ResolveDirect(request DirectRequest, expected *DirectPin) (_ *DirectPackage, resultErr error) {
	if !model.ValidName(request.Name) || !validDigest(request.SHA256) || model.ValidateSourceURL(request.URL) != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: a direct dependency requires a name, source URL and raw archive SHA-256")
	}
	if request.Port != "" && (!portablePath(request.Port) || len(request.Port) > 1024 ||
		strings.Count(request.Port, "/") >= 64 || !filepath.IsAbs(request.Directory)) {
		return nil, fmt.Errorf("MANIFEST_INVALID: direct dependency %s has an invalid workspace port location", request.Name)
	}
	if expected != nil && !validDirectPin(request, *expected) {
		return nil, fmt.Errorf("LOCK_INVALID: invalid direct dependency pins for %s", request.Name)
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.cache, 0o755); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(s.cache, ".direct-")
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(stage)) }()
	pkg := &DirectPackage{store: s, name: request.Name}
	pkg.pin.ArchiveSHA256 = request.SHA256
	if request.Port != "" {
		pkg.portDirectory, pkg.portLocation = request.Directory, request.Port
		if err := pkg.preparePort(request, expected, stage); err != nil {
			return nil, err
		}
		if expected != nil && pkg.pin != *expected {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: direct dependency %s recipe differs from the lock", request.Name)
		}
	}
	pkg.archive, err = s.sourceObjectFrom("", pkg.owner(), request.SHA256, false, []string{request.URL})
	if err != nil {
		return nil, err
	}
	// 未指定工作区配方时从归档中选择独立清单。外置配方则定义展开层数、文件选择和预期树摘要。
	if pkg.recipe == nil {
		if err := pkg.readEmbedded(stage, expected); err != nil {
			return nil, err
		}
	} else {
		port := pkg.recipe.Port.Source
		if err := extractSelectedArchiveFormat(s.ctx, pkg.archive, stage, port.StripComponents, port.IncludeFiles, pkg.pin.ArchiveSHA256, port.TreeSHA256, true); err != nil {
			return nil, err
		}
	}
	if expected != nil && *expected != pkg.pin {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: direct dependency %s archive or manifest differs from the lock", request.Name)
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	// 仅在核实所有固定记录之后才发布基础树。若配方还包含覆盖层或补丁，
	// 随后另行取得最终构建目录。
	pkg.Dir, err = s.cacheSource(pkg.owner(), pkg.pin.SourceTreeSHA256, nil, func(destination string) error {
		if err := platform.Rename(filepath.Join(stage, "tree"), filepath.Join(destination, "tree")); err != nil {
			return err
		}
		return platform.Rename(filepath.Join(stage, "tree.json"), filepath.Join(destination, "tree.json"))
	})
	if err != nil {
		return nil, err
	}
	if pkg.recipe != nil {
		pkg.Dir, err = pkg.Materialize(nil)
		if err != nil {
			return nil, err
		}
	}
	pkg.Pin = pkg.pin
	return pkg, nil
}

// validDirectPin 检查两种清单来源各自允许的固定字段与目录剥离范围，
// 拒绝互相矛盾或缺少必要摘要的锁定记录。
func validDirectPin(request DirectRequest, pin DirectPin) bool {
	if pin.ArchiveSHA256 != request.SHA256 || !validDigest(pin.SourceTreeSHA256) {
		return false
	}
	if request.Port == "" {
		return validDigest(pin.ManifestSHA256) && pin.PortTreeSHA256 == "" && pin.PatchedTreeSHA256 == "" &&
			pin.OverlaySHA256 == "" && (pin.StripComponents == 0 || pin.StripComponents == 1)
	}
	return pin.ManifestSHA256 == "" && validDigest(pin.PortTreeSHA256) && pin.StripComponents >= 0 && pin.StripComponents <= 2 &&
		(pin.PatchedTreeSHA256 == "" || validDigest(pin.PatchedTreeSHA256)) &&
		(pin.OverlaySHA256 == "" || validDigest(pin.OverlaySHA256) && pin.PatchedTreeSHA256 != "")
}

// owner 为直接依赖的对象获取和验证错误提供一致的包名上下文。
func (pkg *DirectPackage) owner() string {
	return "direct dependency " + pkg.name
}

// Materialize 为构建取得同一份已核实的源码树。有外置配方时重用补丁流程，
// hold 用于登记构建结束时的资源释放操作。
func (pkg *DirectPackage) Materialize(hold func(func() error)) (string, error) {
	if pkg.recipe != nil {
		dir, _, err := pkg.recipe.snapshot.MaterializePatched(pkg.recipe, "", nil, pkg.pin.PatchedTreeSHA256, hold)
		return dir, err
	}
	return pkg.store.cacheSource(pkg.owner(), pkg.pin.SourceTreeSHA256, hold, func(stage string) error {
		return extractArchiveWithLayout(pkg.archive, stage, pkg.pin.StripComponents, pkg.pin.ArchiveSHA256, pkg.pin.SourceTreeSHA256, true, nil)
	})
}

// readEmbedded 按归档逻辑布局选择根目录并读取 kaede.toml，验证包名和清单作用域。
// 源码树与清单原文分别计算摘要。
func (pkg *DirectPackage) readEmbedded(stage string, expected *DirectPin) error {
	var treePin string
	if expected != nil {
		treePin = expected.SourceTreeSHA256
	}
	if err := extractArchiveWithLayout(pkg.archive, stage, 0, pkg.pin.ArchiveSHA256, treePin, true, func(x *extractor) error {
		stripped, err := directArchiveRoot(x, stage)
		pkg.pin.StripComponents = stripped
		return err
	}); err != nil {
		return err
	}
	logical, err := loadSourceTreeRecord(stage)
	if err != nil {
		return err
	}
	pkg.pin.SourceTreeSHA256 = treeDigest(logical)
	data, err := readMetadataFile(filepath.Join(stage, "tree"), "kaede.toml", maxSparsePortManifest)
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: embedded kaede.toml: %w", err)
	}
	manifest, err := model.ParseManifest(data)
	if err != nil {
		return fmt.Errorf("MANIFEST_INVALID: embedded kaede.toml for %s: %w", pkg.name, err)
	}
	if manifest.Package.Name != pkg.name {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: direct dependency %s does not match the embedded package name", pkg.name)
	}
	// 下载得到的依赖不能替消费方声明仓库路由、工作区成员、覆盖规则或补丁策略。
	if len(manifest.Registries)+len(manifest.Mirrors)+len(manifest.Workspace.Members)+len(manifest.Overrides)+len(manifest.Patches) != 0 {
		return fmt.Errorf("MANIFEST_INVALID: embedded kaede.toml for %s must describe a standalone dependency", pkg.name)
	}
	pkg.Manifest, pkg.Version, pkg.Revision = manifest, manifest.Package.Version, 1
	pkg.pin.ManifestSHA256 = digestBytes(data)
	return nil
}

// directArchiveRoot 只接受根部或唯一顶层目录中的常规清单。按原始条目类型判定，
// 避免 Windows 的链接副本看起来像合法清单或目录。
func directArchiveRoot(x *extractor, stage string) (int, error) {
	if manifest, exists := x.entries["kaede.toml"]; exists {
		if manifest.Kind != fileEntry {
			return 0, fmt.Errorf("embedded kaede.toml must be a regular archive member")
		}
		return 0, nil
	}
	var root string
	for name := range x.entries {
		first, _, _ := strings.Cut(name, "/")
		if root != "" && root != first {
			return 0, fmt.Errorf("direct archive requires kaede.toml at its root or in its only top-level directory")
		}
		root = first
	}
	if x.entries[root].Kind != directoryEntry || x.entries[root+"/kaede.toml"].Kind != fileEntry {
		return 0, fmt.Errorf("direct archive requires a regular embedded kaede.toml or a workspace port")
	}
	prefix := root + "/"
	relative := make(tree, len(x.entries)-1)
	for name, entry := range x.entries {
		if name == root {
			continue
		}
		name = strings.TrimPrefix(name, prefix)
		// TAR 硬链接相对归档根记录，剥离顶层目录时须同步调整目标。符号链接按所在目录解释，
		// 原文保持不变。
		if entry.Kind == hardlinkEntry {
			target, ok := strings.CutPrefix(entry.Target, prefix)
			if !ok {
				return 0, fmt.Errorf("archive hard link %q leaves the selected package directory", name)
			}
			entry.Target = target
		}
		relative[name] = entry
	}
	inner := filepath.Join(stage, "direct-root")
	if err := platform.Rename(x.path(root), inner); err != nil {
		return 0, err
	}
	if err := os.Remove(x.directory); err != nil {
		return 0, err
	}
	if err := platform.Rename(inner, x.directory); err != nil {
		return 0, err
	}
	x.entries = relative
	return 1, nil
}
