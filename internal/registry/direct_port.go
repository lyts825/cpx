package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// directPortManifest 是直接依赖的工作区配方进入缓存后统一使用的清单名称。
const directPortManifest = "port.toml"

// errDirectPortMissing 仅表示所选路径缺失。
// 只有这种情况允许冻结解析按已有摘要寻找替代副本。
var errDirectPortMissing = errors.New("the selected workspace port is missing")

// Directory 从快照缓存根和已核实的配方树摘要推导目录，不依赖可修改的公开版本字段。
func (recipe *Recipe) Directory() string {
	return filepath.Join(recipe.snapshot.store.cache, "ports", recipe.version.PortTreeSHA256)
}

// preparePort 暂存并验证工作区配方。锁定的配方已经缺失时可从已验证缓存或本地镜像恢复，
// 其他读取错误仍须报告。
func (pkg *DirectPackage) preparePort(request DirectRequest, expected *DirectPin, stage string) error {
	dir := filepath.Join(stage, "port")
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	err := stageWorkspacePort(request.Directory, request.Port, dir)
	if errors.Is(err, errDirectPortMissing) && expected != nil {
		pkg.portMissing = true
		digest := expected.PortTreeSHA256
		cached := filepath.Join(pkg.store.cache, "ports", digest)
		if exists, err := verifyObject(cached, func(dir string) error {
			return pkg.loadDirectPort(dir, digest)
		}); exists || err != nil {
			if err != nil {
				return err
			}
			return pkg.recipe.snapshot.VerifyRecipePatches(pkg.recipe)
		}
		err = pkg.store.copyLocalRecipe(digest, dir)
		if errors.Is(err, fs.ErrNotExist) {
			return pkg.store.missing(pkg.owner(), "workspace port", digest)
		}
	}
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", pkg.owner(), err)
	}
	pin := ""
	if expected != nil {
		pin = expected.PortTreeSHA256
	}
	if err := pkg.loadDirectPort(dir, pin); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", pkg.owner(), err)
	}
	pin = pkg.pin.PortTreeSHA256
	// 用配方树摘要发布缓存对象，并在最终使用前核实声明的每个配方补丁。
	err = publishWithCleanupContext(pkg.store.ctx, pkg.PortRoot, func(dir string) error {
		return pkg.loadDirectPort(dir, pin)
	}, func(to string) error {
		source, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer source.Close()
		return copyPort(source.FS(), to)
	}, platform.RemoveAll)
	if err != nil {
		return err
	}
	return pkg.recipe.snapshot.VerifyRecipePatches(pkg.recipe)
}

// ConfirmWorkspacePort 发布锁文件或镜像之前重新检查工作区配方。
// 仅当初次解析时它就已缺失且使用了已认证副本时，才允许复查时仍然缺失。
func (pkg *DirectPackage) ConfirmWorkspacePort() (resultErr error) {
	if pkg.portLocation == "" {
		return nil
	}
	stage, err := os.MkdirTemp(pkg.store.cache, ".direct-confirm-")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(stage)) }()
	err = stageWorkspacePort(pkg.portDirectory, pkg.portLocation, stage)
	if errors.Is(err, errDirectPortMissing) && pkg.portMissing {
		return nil
	}
	if err != nil {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s port changed after verification: %w", pkg.owner(), err)
	}
	entries, err := scanTree(stage, false, false)
	if err != nil {
		return err
	}
	if treeDigest(entries) != pkg.pin.PortTreeSHA256 {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s port changed after verification", pkg.owner())
	}
	return nil
}

// loadDirectPort 将实际读取的清单与扫描得到的配方树和可选锁定摘要比对，
// 再校验包名、原始归档摘要及覆盖层，生成内部配方。
func (pkg *DirectPackage) loadDirectPort(dir, expected string) error {
	data, err := readMetadataFile(dir, directPortManifest, maxSparsePortManifest)
	if err != nil {
		return err
	}
	entries, err := scanTree(dir, false, false)
	if err != nil {
		return err
	}
	manifest := entries[directPortManifest]
	if manifest.Kind != fileEntry || manifest.SHA256 != digestBytes(data) {
		return fmt.Errorf("workspace port.toml changed while authenticating its recipe tree")
	}
	digest := treeDigest(entries)
	if expected != "" && digest != expected {
		return fmt.Errorf("workspace port tree SHA-256 mismatch: expected %s, got %s", expected, digest)
	}
	port, err := model.ParsePort(data)
	if err != nil {
		return fmt.Errorf("workspace port.toml: %w", err)
	}
	if port.Port.Name != pkg.name || port.Source.Kind != "archive" || port.Source.SHA256 != pkg.pin.ArchiveSHA256 {
		return fmt.Errorf("workspace port must declare the dependency's name and original archive SHA-256")
	}
	overlay, overlaySHA, err := recipeOverlay(entries, port.Source.PatchedTreeSHA256, len(port.Source.Patches))
	if err != nil {
		return err
	}
	version := Version{
		Name: pkg.name, Version: port.Port.Version, Revision: port.Port.Revision,
		ArchiveSHA256: pkg.pin.ArchiveSHA256, SourceTreeSHA256: port.Source.TreeSHA256, PortTreeSHA256: digest,
	}
	// 直接依赖的归档由指定 URL 和摘要确定。这里构造内部快照是为了复用配方补丁和缓存流程，
	// 无需读取仓库索引。
	snapshot := &Snapshot{Name: "@direct", store: pkg.store}
	pkg.recipe = &Recipe{Port: port, Version: version, snapshot: snapshot, version: version,
		strip: port.Source.StripComponents, plainTar: true, includeFiles: slices.Clone(port.Source.IncludeFiles),
		patches: slices.Clone(port.Source.Patches), patchedTree: port.Source.PatchedTreeSHA256,
		overlay: overlay, overlaySHA256: overlaySHA}
	pkg.Manifest, pkg.Version, pkg.Revision = port, version.Version, version.Revision
	pkg.pin.PortTreeSHA256, pkg.pin.SourceTreeSHA256 = digest, port.Source.TreeSHA256
	pkg.pin.StripComponents, pkg.pin.PatchedTreeSHA256, pkg.pin.OverlaySHA256 = port.Source.StripComponents, port.Source.PatchedTreeSHA256, overlaySHA
	pkg.PortRoot = pkg.recipe.Directory()
	return nil
}

// stageWorkspacePort 从工程根逐层打开所选路径并拒绝链接。
// 若末级是文件则仅暂存该配方及配套输入，否则复制完整配方目录。
func stageWorkspacePort(base, relative, destination string) error {
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer func() { root.Close() }()
	parts := strings.Split(relative, "/")
	for i, part := range parts {
		info, err := root.Lstat(part)
		if errors.Is(err, fs.ErrNotExist) {
			return errDirectPortMissing
		}
		if err != nil {
			return err
		}
		if i == len(parts)-1 && info.Mode().IsRegular() {
			return stageWorkspacePortFile(root, part, info, destination)
		}
		if !info.IsDir() {
			return fmt.Errorf("workspace port path %q contains a link or nondirectory component", relative)
		}
		next, err := openWorkspacePortDirectory(root, part, info)
		if err != nil {
			return err
		}
		root.Close()
		root = next
	}
	info, err := root.Lstat(directPortManifest)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxSparsePortManifest {
		return fmt.Errorf("workspace port.toml must be a bounded regular file")
	}
	return copyPort(root.FS(), destination)
}

// stageWorkspacePortFile 文件选择器只纳入指定清单和同级的 patches、overlay 目录。
// 目录选择器则明确包含整个目录的内容。
func stageWorkspacePortFile(root *os.Root, location string, expected fs.FileInfo, destination string) error {
	file, err := root.Open(location)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(expected, info) || !info.Mode().IsRegular() || info.Size() > maxSparsePortManifest {
		return fmt.Errorf("workspace port must be a bounded regular file")
	}
	data, err := readFetchLimit(file, maxSparsePortManifest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(destination, directPortManifest), data, 0o644); err != nil {
		return err
	}
	for _, name := range []string{"patches", overlayDirectory} {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("workspace recipe %s must be a regular directory", name)
		}
		if err := copyWorkspacePortCompanion(root, name, info, filepath.Join(destination, name)); err != nil {
			return err
		}
	}
	return nil
}

// copyWorkspacePortCompanion 核对配套目录的文件身份，
// 再按常规配方复制规则将其内容写入新目录。
func copyWorkspacePortCompanion(root *os.Root, name string, expected fs.FileInfo, destination string) error {
	dir, err := openWorkspacePortDirectory(root, name, expected)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := os.Mkdir(destination, 0o755); err != nil {
		return err
	}
	return copyPort(dir.FS(), destination)
}

// openWorkspacePortDirectory 在受限根内打开子目录，
// 核对实际句柄与遍历时获取的信息是否指向同一个目录。
func openWorkspacePortDirectory(root *os.Root, name string, expected fs.FileInfo) (*os.Root, error) {
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat(".")
	if err != nil || !os.SameFile(expected, info) {
		dir.Close()
		return nil, fmt.Errorf("workspace port directory %q changed while opening", name)
	}
	return dir, nil
}
