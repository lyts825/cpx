package resolve

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/model"
	"kaede/internal/registry"
	"github.com/Masterminds/semver/v3"
)

// dependencyMutation 把依赖增删请求或注册表迁移交给同一个工作区求解和提交流程。
type dependencyMutation struct {
	migration *migrationRequest
	specs     []string
	opt       DependencyOptions
}

// manifestEdit 暂存相对路径、原始字节与拟写入内容。others 保存同一事务涉及的其他成员，
// automatic 记录需要在第一轮求解后补全版本的依赖。
type manifestEdit struct {
	path          string
	before, after []byte
	automatic     map[string]bool
	dev           bool
	others        map[string]*manifestEdit
}

// DependencyNames 按忽略大小写的键查找原始拼写，让重复编辑沿用清单中的名称。
func DependencyNames(dependencies map[string]model.Dependency) map[string]string {
	names := make(map[string]string, len(dependencies))
	for name := range dependencies {
		names[strings.ToLower(name)] = name
	}
	return names
}

// dependencyGroup 选择本次增删操作对应的依赖集合，防止开发依赖和普通依赖互相覆盖。
func dependencyGroup(manifest *model.Manifest, dev bool) map[string]model.Dependency {
	if dev {
		return manifest.DevDependencies
	}
	return manifest.Dependencies
}

// dependencyTable 将依赖分组转换为清单表名，供语法树编辑和错误提示共用。
func dependencyTable(dev bool) string {
	if dev {
		return "dev-dependencies"
	}
	return "dependencies"
}

// editDependency 先定位目标清单，再基于快照生成修改。仅指定路径时，
// 相对于所选成员解析该路径并从依赖自己的清单推断包名。
func editDependency(root string, rootData []byte, overrides map[string]model.Dependency, store *registry.Store, mutation dependencyMutation, action projectAction) (*manifestEdit, error) {
	edit, err := selectManifest(root, rootData, mutation.opt.Package)
	if err != nil {
		return nil, err
	}
	if action == removeDependency {
		edit.after, err = removeManifestDependencyGroup(edit.before, mutation.specs, mutation.opt.Dev)
		return edit, err
	}
	specs := mutation.specs
	if mutation.opt.Path != "" && (len(specs) == 0 || len(specs) == 1 && specs[0] == "") {
		dependencyPath, err := cleanPath(filepath.Join(root, filepath.Dir(edit.path)), mutation.opt.Path)
		if err != nil {
			return nil, err
		}
		dependency, err := model.LoadManifest(dependencyPath)
		if err != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: read path dependency %s: %w", mutation.opt.Path, err)
		}
		specs = []string{dependency.Package.Name}
	}
	edit.dev = mutation.opt.Dev
	edit.after, edit.automatic, err = prepareDependencyAdd(edit.before, store, specs, mutation.opt, overrides)
	return edit, err
}

// selectManifest 在根包及已声明成员中按包名查找可编辑的清单。
// 无根包的工作区必须明确选择成员，返回前还会校验编辑路径。
func selectManifest(root string, data []byte, packageName string) (*manifestEdit, error) {
	manifest, err := model.ParseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: %s: %w", filepath.Join(root, "kaede.toml"), err)
	}
	if manifest.Package.Name != "" && (packageName == "" || packageName == manifest.Package.Name) {
		if _, err := checkedEditPath(root, "kaede.toml"); err != nil {
			return nil, err
		}
		return &manifestEdit{path: "kaede.toml", before: data}, nil
	}
	if packageName == "" {
		return nil, fmt.Errorf("USAGE: specify --package for a virtual workspace")
	}
	if !model.ValidName(packageName) {
		return nil, fmt.Errorf("USAGE: invalid workspace package name %q", packageName)
	}
	for _, member := range manifest.Workspace.Members {
		dir, err := cleanPath(root, member)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, "kaede.toml")
		before, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q: %w", member, err)
		}
		m, err := model.ParseManifest(before)
		if err != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q: %w", member, err)
		}
		if m.Package.Name == packageName {
			name := relative(root, path)
			if _, err := checkedEditPath(root, name); err != nil {
				return nil, err
			}
			return &manifestEdit{path: name, before: before}, nil
		}
	}
	return nil, fmt.Errorf("MANIFEST_INVALID: workspace package %q is not declared", packageName)
}

// find 按工作区相对路径查找暂存的清单，未传入编辑时直接返回 nil。
func (e *manifestEdit) find(path string) *manifestEdit {
	if e == nil || e.path == path {
		return e
	}
	return e.others[path]
}

// all 先返回主编辑，再按路径排序其他编辑，保证事务写入和复核顺序稳定。
func (e *manifestEdit) all() []*manifestEdit {
	if e == nil {
		return nil
	}
	items := []*manifestEdit{e}
	for _, path := range sortedKeys(e.others) {
		items = append(items, e.others[path])
	}
	return items
}

// rootData 只有根清单也在本批修改中时才用新内容替代原始字节。
func (e *manifestEdit) rootData(before []byte) []byte {
	if first := e.find("kaede.toml"); first != nil {
		return first.after
	}
	return before
}

// checkUnchanged 提交前重新检查每个成员的真实位置及原始内容，避免覆盖求解期间的编辑。
func (e *manifestEdit) checkUnchanged(root string) error {
	for _, m := range e.all() {
		path, err := checkedEditPath(root, m.path)
		if err != nil {
			return err
		}
		if err := requireContent(path, m.before); err != nil {
			return err
		}
	}
	return nil
}

// pinSelectedVersions 为首次添加且省略版本的依赖推导兼容约束。
// 只收集所选成员直接请求的目标依赖，
// 完成替换后还需由调用方对整个矩阵重新求解。
func (e *manifestEdit) pinSelectedVersions(w *workspace, store *registry.Store, results []resolved) error {
	manifest, err := model.ParseManifest(e.after)
	if err != nil {
		return err
	}
	memberDir, err := cleanPath(w.root, filepath.Dir(e.path))
	if err != nil {
		return err
	}
	group := dependencyGroup(manifest, e.dev)
	selected := make(map[string]*semver.Version, len(e.automatic))
	for _, result := range results {
		if result.job.root.dir != memberDir {
			continue
		}
		for _, edge := range result.state.edges[result.state.root] {
			if edge.dev != e.dev || !e.automatic[edge.alias] || edge.child.context != "target" {
				continue
			}
			candidate, err := semver.StrictNewVersion(result.nodes[edge.child].version)
			if err != nil {
				return err
			}
			// 各矩阵行可能选中不同版本。取其中最低者作为兼容范围的下限，避免排除已有的低版本选择。
			if previous := selected[edge.alias]; previous == nil || candidate.LessThan(previous) {
				selected[edge.alias] = candidate
			}
		}
	}
	replace := make(map[string]bool, len(e.automatic))
	entries := make([]DependencyEntry, 0, len(e.automatic))
	for _, name := range sortedKeys(e.automatic) {
		value := group[name]
		version := selected[name]
		if version == nil {
			// 可选依赖未启用或未被目标引用时没有求解边，改从声明的来源中选择最高可用版本。
			version, err = highestDeclaredVersion(w, store, memberDir, name, value)
			if err != nil {
				return err
			}
		}
		value.Version = fmt.Sprintf("^%d.%d.%d", version.Major(), version.Minor(), version.Patch())
		replace[name] = true
		entries = append(entries, DependencyEntry{Name: name, Value: value})
	}
	field := dependencyTable(e.dev)
	data, err := removeDependencyDeclarations(e.after, field, replace)
	if err != nil {
		return err
	}
	e.after, err = insertManifestDependencies(data, field, entries)
	return err
}

// highestDeclaredVersion 没有实际依赖边时，路径包沿用自身版本，
// 注册表包从符合约束且未撤回的候选中选最高版本。
func highestDeclaredVersion(w *workspace, store *registry.Store, dir, name string, value model.Dependency) (*semver.Version, error) {
	value, dir, _ = w.override(name, value, dir)
	if value.Path != "" {
		path, err := cleanPath(dir, value.Path)
		if err != nil {
			return nil, err
		}
		pkg := w.locals[path]
		if pkg == nil || pkg.manifest == nil || pkg.err != nil {
			return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: %s: package %q requires path %s", dir, name, path)
		}
		return semver.StrictNewVersion(pkg.manifest.Package.Version)
	}
	snapshot, err := store.Snapshot(value.Registry, "")
	if err != nil {
		return nil, err
	}
	constraint, err := semver.NewConstraint(value.Version)
	if err != nil {
		return nil, err
	}
	var best *semver.Version
	candidates, err := snapshot.PackageVersions(name)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: package %s missing from registry %s snapshot %s", name, value.Registry, snapshot.SHA256)
	}
	for _, candidate := range candidates {
		version, err := semver.StrictNewVersion(candidate.Version)
		if err == nil && !candidate.Yanked && constraint.Check(version) && (best == nil || version.GreaterThan(best)) {
			best = version
		}
	}
	if best == nil {
		return nil, fmt.Errorf("VERSION_CONFLICT: no eligible version of %s/%s; specify a version constraint", value.Registry, name)
	}
	return best, nil
}
