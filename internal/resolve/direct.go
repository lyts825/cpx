package resolve

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/registry"
)

// directKind 在锁中标记按地址和内容摘要引入的包，区别于由注册表快照定位的包。
const directKind = "direct"

// directPrefix 用固定前缀区分直接来源与仓库、工作区或 SDK 前缀依赖，
// 便于在锁文件和诊断中还原来源。
const directPrefix = directKind + ":"

// directID 用版本、修订、归档摘要和可选配方树摘要构造直连包身份。
// 锁内不记录提供配方的本机路径或下载地址。
func directID(name, version string, revision int, pin registry.DirectPin) string {
	id := fmt.Sprintf("%s%s@%s#%d/%s", directPrefix, name, version, revision, pin.ArchiveSHA256)
	if pin.PortTreeSHA256 != "" {
		id += "/" + pin.PortTreeSHA256
	}
	return id
}

// directSource 登记直连请求，返回供本轮求解区分来源的键。
func (s *solver) directSource(alias string, dep model.Dependency, dir string) string {
	// 同一归档可以搭配不同本地配方。求解期间用提供方路径区分，写锁时改用已验证的内容摘要。
	source := directPrefix + dep.SHA256
	if dep.Port != "" {
		source += "/" + filepath.Clean(filepath.Join(dir, dep.Port))
	}
	if _, exists := s.directRequests[source]; !exists {
		s.directRequests[source] = registry.DirectRequest{
			Name: alias, URL: dep.URL, SHA256: dep.SHA256, Port: dep.Port, Directory: dir,
		}
	}
	return source
}

// directChoice 根据声明和可选旧锁取回直连包。缓存按来源、包名和重放标识分开，
// 命中后也要核对实际身份、固定字段和补丁顺序。
func (s *solver) directChoice(key packageKey, source, path string) (*choice, error) {
	request := s.directRequests[source]
	request.Name = key.name
	var prior *packageLock
	id := ""
	if s.pinned != nil {
		id = s.preferred[key]
		prior = s.pinned.pkg(id)
		if prior == nil || prior.Kind != directKind || prior.ArchiveSHA256 != request.SHA256 ||
			(prior.PortTreeSHA256 != "") != (request.Port != "") {
			return nil, unavailableMetadata{fmt.Errorf("LOCK_INVALID: %s has no direct dependency record matching the declared source", path)}
		}
	}
	lookup := source + "\x00" + key.name + "\x00" + id
	direct := s.directs[lookup]
	if direct == nil {
		var expected *registry.DirectPin
		if prior != nil {
			pinned := prior.directPin()
			expected = &pinned
		}
		var err error
		direct, err = s.store.ResolveDirect(request, expected)
		if err != nil {
			return nil, unavailableMetadata{fmt.Errorf("%s: %w", path, err)}
		}
		s.directs[lookup] = direct
	}
	actual := directID(key.name, direct.Version, direct.Revision, direct.Pin)
	candidate := &choice{id: actual, source: source, version: direct.Version, direct: direct, manifest: direct.Manifest}
	if prior != nil && (id != actual || prior.directPin() != direct.Pin ||
		!slices.Equal(prior.PatchSHA256, candidate.manifest.Source.Patches)) {
		return nil, unavailableMetadata{fmt.Errorf("LOCK_INVALID: %s direct package differs from the verified artifact", path)}
	}
	return candidate, nil
}

// dependencyDirectory 选择依赖声明所处的目录。直连包附带外部配方时以配方目录为准，
// 使用内嵌清单时才相对归档内容解释。
func (c *choice) dependencyDirectory() string {
	switch {
	case c.local != nil:
		return c.local.dir
	case c.direct != nil && c.direct.PortRoot != "":
		return c.direct.PortRoot
	case c.direct != nil:
		return c.direct.Dir
	case c.recipe != nil:
		return c.recipe.Directory()
	default:
		return ""
	}
}

// sourceObjectKey 生成本轮源码准备的去重键。直连包使用完整内容标识，注册表包按配方树共享。
func (c *choice) sourceObjectKey() string {
	if c.direct != nil {
		return c.id
	}
	return c.versionRecord.PortTreeSHA256
}

// graphManifest 为使用内嵌清单的直连包补充已核验的归档信息。先复制清单，
// 避免影响其他求解任务。
func (c *choice) graphManifest() *model.Manifest {
	if c.direct == nil || c.direct.PortRoot != "" {
		return c.manifest
	}
	manifest := *c.manifest
	pin := c.direct.Pin
	manifest.Source = model.Source{
		Kind: "archive", SHA256: pin.ArchiveSHA256, TreeSHA256: pin.SourceTreeSHA256, StripComponents: pin.StripComponents,
	}
	return &manifest
}

// confirmDirectPorts 提交前按直连包去重复核工作区内的外部配方，内容变化时触发重新求解。
func confirmDirectPorts(results []resolved) error {
	checked := make(map[*registry.DirectPackage]bool)
	for _, result := range results {
		for _, key := range orderedPackages(result.nodes) {
			c := result.nodes[key]
			if c.direct == nil || c.direct.PortRoot == "" || checked[c.direct] {
				continue
			}
			if err := c.direct.ConfirmWorkspacePort(); err != nil {
				return fmt.Errorf("%w: %s: %v", errWorkspaceChanged, c.id, err)
			}
			checked[c.direct] = true
		}
	}
	return nil
}

// archiveProject 识别直接使用归档清单的项目，并把相同的根目录和来源身份传给它的路径依赖。
func (c *choice) archiveProject() (root, owner string) {
	switch {
	case c.local != nil:
		return c.local.archiveRoot, c.local.archiveOwner
	case c.direct != nil && c.direct.PortRoot == "":
		return c.direct.Dir, "archive:" + c.direct.Pin.SourceTreeSHA256
	default:
		return "", ""
	}
}

// archivedPath 把归档内的路径依赖限制在已验证目录树内，以归档身份和相对路径生成节点标识。
// 读取错误暂存在本地候选中，实际选中时再报告。
func (s *solver) archivedPath(root, owner, dir, name string) (string, error) {
	full := filepath.Clean(filepath.Join(dir, name))
	rel, err := filepath.Rel(root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("MANIFEST_INVALID: path %q escapes the authenticated dependency archive", name)
	}
	if s.workspace.locals[full] != nil {
		return full, nil
	}
	pkg := &localPackage{id: owner + "/path:" + filepath.ToSlash(rel), dir: full, archiveRoot: root, archiveOwner: owner}
	pkg.manifest, pkg.err = readArchivedManifest(root, rel)
	s.workspace.locals[full] = pkg
	return full, nil
}

// readArchivedManifest 从归档根句柄逐级检查目录，只读取有大小限制的普通清单文件。
// 归档中的包不能替消费方设置注册表路由、补丁或覆盖项。
func readArchivedManifest(root, dir string) (*model.Manifest, error) {
	base, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	current := "."
	if dir != "." {
		for _, part := range strings.Split(dir, string(filepath.Separator)) {
			current = filepath.Join(current, part)
			info, err := base.Lstat(current)
			if err != nil {
				return nil, err
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("path dependency crosses a link or non-directory")
			}
		}
	}
	path := filepath.Join(current, "kaede.toml")
	info, err := base.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("authenticated dependency manifest must be a regular file")
	}
	file, err := base.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const maxManifestBytes = 16 << 20
	content, err := io.ReadAll(io.LimitReader(file, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(content) > maxManifestBytes {
		return nil, fmt.Errorf("authenticated dependency manifest exceeds %d bytes", maxManifestBytes)
	}
	m, err := model.ParseManifest(content)
	if err != nil {
		return nil, err
	}
	if len(m.Registries) != 0 || len(m.Mirrors) != 0 || len(m.Patches) != 0 || len(m.Overrides) != 0 {
		return nil, errors.New("registry configuration, patches and overrides belong to the consumer workspace")
	}
	if m.Package.Name == "" {
		return nil, errors.New("authenticated dependency manifest must declare a named package")
	}
	return m, nil
}
