package resolve

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/model"
)

// workspace 保存一次求解所见的工作区。members 是可作为根的成员，
// locals 还包括按路径引入的包。
// rows 是平台与特性组合，jobs 将每行展开到适用的根目标。
type workspace struct {
	root     string
	manifest *model.Manifest
	members  map[string]*localPackage
	locals   map[string]*localPackage
	rows     []model.ResolveTarget
	jobs     []job
	hash     string
	sdk      map[string]*model.PrebuiltPackage
	sdkHold  func(func() error)
}

// localPackage 将清单和所在目录关联。路径依赖可以暂存加载错误，
// 直到实际选中该来源时再报告。
// 归档内的包还记录所属归档，限制相对路径可访问的范围。
type localPackage struct {
	id           string
	dir          string
	manifest     *model.Manifest
	err          error
	archiveRoot  string
	archiveOwner string
}

// job 表示一个根目标在一行矩阵条件下的求解任务。domain 由工作区包和目标名共同确定。
type job struct {
	domain string
	root   *localPackage
	target model.Target
	row    model.ResolveTarget
}

// loadWorkspace 将拟提交的清单与其余磁盘文件组成工作区快照，检查成员、共享依赖和环境选择。
// 随后枚举任务并计算只覆盖求解输入的摘要。
func loadWorkspace(root string, data []byte, edit *manifestEdit) (*workspace, error) {
	manifest, err := model.ParseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: %s: %w", filepath.Join(root, "kaede.toml"), err)
	}
	w := &workspace{
		root:     root,
		manifest: manifest,
		members:  make(map[string]*localPackage),
		locals:   make(map[string]*localPackage),
	}
	first := &localPackage{id: "workspace:" + manifest.Package.Name, dir: root, manifest: manifest}
	w.members[first.dir] = first
	if manifest.Package.Name == "" {
		first.id = "workspace:"
	}
	for _, path := range manifest.Workspace.Members {
		dir, err := cleanPath(root, path)
		if err != nil {
			return nil, err
		}
		if _, exists := w.members[dir]; exists {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q is duplicated", path)
		}
		var m *model.Manifest
		// 成员可能正由 add、remove 或迁移命令编辑。优先使用暂存内容，避免把新锁解到旧清单上。
		if edit := edit.find(relative(root, filepath.Join(dir, "kaede.toml"))); edit != nil {
			m, err = model.ParseManifest(edit.after)
		} else {
			m, err = model.LoadManifest(dir)
		}
		if err != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q: %w", path, err)
		}
		if m.Package.Name == "" {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q must have a named package", path)
		}
		if m.Environments != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q declares [environments]; declare them in the workspace root", path)
		}
		if len(m.Patches) != 0 {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q declares [patches]; declare them in the workspace root", path)
		}
		if len(m.Workspace.Dependencies) != 0 {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q declares [workspace.dependencies]; declare them in the workspace root", path)
		}
		if len(m.Registries) != 0 || len(m.Mirrors) != 0 {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q declares registry configuration; declare it in the workspace root", path)
		}
		w.members[dir] = &localPackage{id: "workspace:" + m.Package.Name, dir: dir, manifest: m}
	}
	memberNames := make(map[string]string)
	for _, dir := range sortedKeys(w.members) {
		pkg := w.members[dir]
		if other, exists := memberNames[pkg.id]; exists {
			return nil, fmt.Errorf("MANIFEST_INVALID: duplicate workspace name %s at %s and %s", pkg.id, other, dir)
		}
		memberNames[pkg.id] = dir
		w.locals[dir] = pkg
	}
	for _, dir := range sortedKeys(w.members) {
		pkg := w.members[dir]
		if err := w.checkInheritedDependencies(pkg); err != nil {
			return nil, err
		}
		w.loadPaths(pkg)
	}
	for _, dep := range manifest.Overrides {
		if dep.Path != "" {
			w.loadPath(root, dep.Path)
		}
	}
	// 没有显式矩阵时按当前主机生成运行所需的默认行。
	// 只有清单实际声明的行进入摘要，避免隐式的本机值改变工程身份。
	w.rows = slices.Clone(manifest.Workspace.ResolveTargets)
	if len(w.rows) == 0 {
		w.rows = []model.ResolveTarget{{Target: model.HostTarget()}}
	}
	hashedRows := make([]model.ResolveTarget, 0, len(manifest.Workspace.ResolveTargets))
	rowKeys := make(map[string]bool)
	for i, row := range w.rows {
		if row.Host == "" {
			row.Host = model.DefaultHostForTarget(row.Target)
		}
		if row.RootFeatures != nil {
			row.RootFeatures = unique(row.RootFeatures)
		}
		if len(row.Conditions) == 0 {
			row.Conditions = nil
		}
		if !model.SupportedTarget(row.Target) || !model.SupportedTarget(row.Host) {
			return nil, fmt.Errorf("TARGET_UNSUPPORTED: resolve-targets host=%s target=%s", row.Host, row.Target)
		}
		rowKey := canonical(row)
		if rowKeys[rowKey] {
			return nil, fmt.Errorf("MANIFEST_INVALID: duplicate resolve-targets row for %s -> %s", row.Host, row.Target)
		}
		rowKeys[rowKey] = true
		w.rows[i] = row
		if len(manifest.Workspace.ResolveTargets) != 0 {
			hashedRows = append(hashedRows, row)
		}
	}
	slices.SortFunc(w.rows, func(a, b model.ResolveTarget) int {
		return strings.Compare(canonical(a), canonical(b))
	})
	slices.SortFunc(hashedRows, func(a, b model.ResolveTarget) int {
		return strings.Compare(canonical(a), canonical(b))
	})
	for _, row := range w.rows {
		jobs, err := w.jobsForRow(row, "")
		if err != nil {
			return nil, err
		}
		w.jobs = append(w.jobs, jobs...)
	}
	if err := w.checkEnvironmentRows(); err != nil {
		return nil, err
	}
	slices.SortFunc(w.jobs, func(a, b job) int {
		if order := strings.Compare(a.domain, b.domain); order != 0 {
			return order
		}
		return strings.Compare(canonical(a.row), canonical(b.row))
	})
	// 对显式按 profile 求解的旧工程保留原有摘要规则。
	legacyProfile := slices.ContainsFunc(w.rows, func(row model.ResolveTarget) bool {
		return row.Conditions["profile"] != ""
	})
	inputs := make(map[string]any)
	for _, pkg := range w.locals {
		if pkg.manifest != nil {
			inputs[relative(root, pkg.dir)] = packageInputs(pkg.manifest, legacyProfile)
		} else {
			inputs[relative(root, pkg.dir)] = nil
		}
	}
	members := make([]string, 0, len(w.members))
	for dir := range w.members {
		members = append(members, relative(root, dir))
	}
	slices.Sort(members)
	// 包和成员以相对路径标识。对无序输入排序后再编码，使工程搬迁或遍历顺序不影响锁。
	hashable := struct {
		Policy        int
		Rows          []model.ResolveTarget
		Packages      map[string]any
		Members       []string
		Overrides     map[string]model.Dependency
		DefaultTarget string
		Patches       map[string][]model.Patch    `json:",omitempty"`
		Shared        map[string]model.Dependency `json:",omitempty"`
	}{
		Policy:        1,
		Rows:          hashedRows,
		Packages:      inputs,
		Members:       members,
		Overrides:     manifest.Overrides,
		DefaultTarget: manifest.Workspace.DefaultTarget,
		Patches:       manifest.Patches,
		Shared:        manifest.Workspace.Dependencies,
	}
	digest := sha256.Sum256([]byte(canonical(hashable)))
	w.hash = hex.EncodeToString(digest[:])
	return w, nil
}

// loadPaths 沿继承和覆盖后的声明查找路径依赖。开发依赖只从工作区成员继续展开。
func (w *workspace) loadPaths(pkg *localPackage) {
	entriesByKind := []map[string]model.Dependency{pkg.manifest.Dependencies, pkg.manifest.BuildDependencies}
	if w.members[pkg.dir] != nil {
		entriesByKind = append(entriesByKind, pkg.manifest.DevDependencies)
	}
	for _, entries := range entriesByKind {
		for _, name := range sortedKeys(entries) {
			dep, dir := w.inherit(name, entries[name], pkg.dir)
			dep, dir, _ = w.override(name, dep, dir)
			if dep.Path == "" {
				continue
			}
			w.loadPath(dir, dep.Path)
		}
	}
}

// loadPath 缓存本地包并递归加载子路径。递归前先登记路径，避免环形引用造成无限递归。
func (w *workspace) loadPath(dir, name string) {
	path, err := cleanPath(dir, name)
	if err != nil || w.locals[path] != nil {
		return
	}
	p := &localPackage{id: "path:" + relative(w.root, path), dir: path}
	p.manifest, p.err = model.LoadManifest(path)
	if p.err == nil && len(p.manifest.Patches) != 0 {
		p.manifest = nil
		p.err = fmt.Errorf("MANIFEST_INVALID: path dependency %q declares [patches]; declare them in the workspace root", p.id)
	}
	if p.err == nil && (len(p.manifest.Registries) != 0 || len(p.manifest.Mirrors) != 0) {
		p.manifest = nil
		p.err = fmt.Errorf("MANIFEST_INVALID: path dependency %q declares registry configuration; declare it in the workspace root", p.id)
	}
	if p.err == nil {
		p.err = w.checkInheritedDependencies(p)
	}
	w.locals[path] = p
	if p.err == nil {
		w.loadPaths(p)
	}
}

// checkInheritedDependencies 仅允许工作区成员引用根清单已声明的共享依赖，
// 外部路径包不能借用消费方的配置。
func (w *workspace) checkInheritedDependencies(pkg *localPackage) error {
	member := w.members[pkg.dir] != nil
	tables := []map[string]model.Dependency{pkg.manifest.Dependencies, pkg.manifest.BuildDependencies}
	if member {
		tables = append(tables, pkg.manifest.DevDependencies)
	}
	for _, table := range tables {
		for _, name := range sortedKeys(table) {
			if !table[name].Workspace {
				continue
			}
			if !member {
				return fmt.Errorf("MANIFEST_INVALID: %s: dependency %q can inherit only as a workspace member", pkg.id, name)
			}
			if _, ok := w.manifest.Workspace.Dependencies[name]; !ok {
				return fmt.Errorf("MANIFEST_INVALID: %s: dependency %q is not declared in [workspace.dependencies]", pkg.id, name)
			}
		}
	}
	return nil
}

// inherit 返回合并后的声明及解释相对路径的基准目录。共享来源写在根清单中，
// 因此从根目录解析。
func (w *workspace) inherit(name string, dependency model.Dependency, dir string) (model.Dependency, string) {
	if !dependency.Workspace {
		return dependency, dir
	}
	shared := w.manifest.Workspace.Dependencies[name]
	return model.InheritDependency(dependency, shared), w.root
}

// override 应用根级覆盖。替换来源时清除与新来源冲突的字段，单独指定版本时保留原位置。
func (w *workspace) override(name string, d model.Dependency, dir string) (model.Dependency, string, bool) {
	o, ok := w.manifest.Overrides[name]
	if !ok {
		return d, dir, false
	}
	if o.Registry != "" {
		d.Registry, d.Path = o.Registry, ""
		d.Prefix = ""
		d.URL, d.SHA256, d.Port = "", "", ""
	}
	if o.Path != "" {
		d.Registry, d.Path, dir = "", o.Path, w.root
		d.Prefix = ""
		d.URL, d.SHA256, d.Port = "", "", ""
	}
	if o.Version != "" {
		d.Version = o.Version
	}
	return d, dir, true
}

// appliesToRoot 预判包是否在当前平台上至少有一个潜在的根目标，稍后再根据完整特性筛选。
func appliesToRoot(m *model.Manifest, row model.ResolveTarget) bool {
	return supported(m, row.Host, row.Target, row.Conditions) && slices.ContainsFunc(m.Targets, func(target model.Target) bool {
		return potentialTarget(target.When, row.Host, row.Target, row.Conditions)
	})
}

// jobsForRow 按成员各自声明的特性展开可用目标。
// 行中请求的每个特性至少要由一个适用成员声明，
// 不要求所有成员提供相同的特性集。
func (w *workspace) jobsForRow(row model.ResolveTarget, selectedPackage string) ([]job, error) {
	var jobs []job
	_, requested := rowFeatures(row)
	declared := make(map[string]bool)
	for _, dir := range sortedKeys(w.members) {
		pkg := w.members[dir]
		if !appliesToRoot(pkg.manifest, row) {
			continue
		}
		defaults, rootRequested := rootFeatures(pkg.manifest, row)
		for _, name := range rootRequested {
			declared[name] = true
		}
		if selectedPackage != "" && pkg.manifest.Package.Name != selectedPackage {
			continue
		}
		features, _, _, err := activeFeatures(pkg.manifest, defaults, nil, rootRequested, true, pkg.id)
		if err != nil {
			return nil, fmt.Errorf("host=%s target=%s: %w", row.Host, row.Target, err)
		}
		for _, target := range pkg.manifest.Targets {
			if model.MatchesFeatureConditions(target.When, row.Host, row.Target, row.Conditions, features) {
				jobs = append(jobs, job{domain: pkg.id + "/" + target.Name, root: pkg, target: target, row: row})
			}
		}
	}
	for _, name := range requested {
		if !declared[name] {
			return nil, fmt.Errorf("FEATURE_CONFLICT: host=%s target=%s: no supported workspace package declares root feature %q", row.Host, row.Target, name)
		}
	}
	return jobs, nil
}

// active 依次使用显式目标、工作区默认目标和当前主机选择任务。
// 第二个返回值标明是否使用临时行，调用方不能把临时结果写回共享锁。
func (w *workspace) active(opt Options, allowTemporary bool) ([]job, bool, error) {
	target := opt.Target
	host := model.HostTarget()
	if target == "" {
		target = w.manifest.Workspace.DefaultTarget
	}
	if target == "" {
		target = host
	}
	if opt.WorkspacePackage != "" {
		found := false
		for _, member := range w.members {
			if member.manifest.Package.Name == opt.WorkspacePackage {
				found = true
				break
			}
		}
		if !found {
			return nil, false, fmt.Errorf("USAGE: workspace package %q does not exist", opt.WorkspacePackage)
		}
	}
	selected, temporary, err := w.activeRow(host, target, opt, allowTemporary)
	if err != nil && opt.CrossCompile && host != target &&
		!slices.ContainsFunc(w.rows, func(r model.ResolveTarget) bool { return r.Host == host && r.Target == target }) {
		if opt.Locked || opt.Frozen {
			return nil, false, fmt.Errorf("%w（请在 workspace.resolve-targets 声明 host = %q, target = %q 后运行 kaede lock）", err, host, target)
		}
		// 交叉构建可沿用目标平台原生行的特性，但构建工具必须在实际主机上运行。
		// 这个临时组合不能覆盖原生锁。
		if native, _, nativeErr := w.activeRow(target, target, opt, allowTemporary); nativeErr == nil {
			selected, temporary, err = native, true, nil
			selected.Host = host
		}
	}
	if err != nil && opt.LocalMSVC && host == model.WindowsTarget && target == model.MSVCTarget &&
		!slices.ContainsFunc(w.rows, func(r model.ResolveTarget) bool { return r.Host == host && r.Target == target }) {
		if opt.Locked || opt.Frozen {
			return nil, false, fmt.Errorf("%w（请在 workspace.resolve-targets 声明 %s 后运行 kaede lock，或使用 --compiler default）", err, target)
		}
		// 本机 VS 可以沿用 Windows 行的特性，改用 MSVC ABI 单独求解。
		if native, _, nativeErr := w.activeRow(host, host, opt, allowTemporary); nativeErr == nil {
			selected, temporary, err = native, true, nil
			selected.Target = target
		}
	}
	if err != nil {
		return nil, false, err
	}
	candidates := w.jobs
	if temporary {
		selectedPackage := ""
		if opt.AllFeatures {
			selectedPackage = opt.WorkspacePackage
		}
		candidates, err = w.jobsForRow(selected, selectedPackage)
		if err != nil {
			return nil, false, err
		}
	}
	rowKey := canonical(selected)
	var jobs []job
	for _, job := range candidates {
		if (temporary || canonical(job.row) == rowKey) && (opt.WorkspacePackage == "" || job.root.manifest.Package.Name == opt.WorkspacePackage) {
			jobs = append(jobs, job)
		}
	}
	if len(jobs) == 0 {
		subject := "the workspace"
		if opt.WorkspacePackage != "" {
			subject = "workspace package " + opt.WorkspacePackage
		}
		return nil, false, fmt.Errorf("TARGET_UNSUPPORTED: host=%s target=%s: %s has no applicable root target", host, target, subject)
	}
	return jobs, temporary, nil
}

// packageInputs 提取会影响求解的包字段。源码列表和编译参数通常只影响构建缓存，
// 不应迫使依赖重新求解。显式按 profile 求解的旧矩阵另保留相应条件边。
func packageInputs(m *model.Manifest, legacyProfile bool) any {
	type platformInput struct {
		When         map[string]string
		Dependencies []string
	}
	type targetInput struct {
		Name, Kind            string
		When                  map[string]string
		Dependencies          []string
		Platform              []platformInput
		DefaultExportDisabled bool `json:",omitempty"`
	}
	targets := make([]targetInput, 0, len(m.Targets))
	for _, target := range m.Targets {
		entry := targetInput{Name: target.Name, Kind: target.Kind, When: target.When, Dependencies: target.Dependencies}
		entry.DefaultExportDisabled = model.LibraryTarget(target.Kind) && target.DefaultExport != nil && !*target.DefaultExport
		for _, condition := range target.Platform {
			if len(condition.Dependencies) != 0 && (legacyProfile || condition.When["profile"] == "") {
				entry.Platform = append(entry.Platform, platformInput{condition.When, condition.Dependencies})
			}
		}
		targets = append(targets, entry)
	}
	slices.SortFunc(targets, func(a, b targetInput) int { return strings.Compare(a.Name, b.Name) })
	return struct {
		Name, Version                   string
		Targets                         []targetInput
		Dependencies, BuildDependencies map[string]model.Dependency
		Features                        map[string][]string
		MutexFeatures                   [][]string
		Supports                        []map[string]string
		PairedDependencies              map[string]string
		DevDependencies                 map[string]model.Dependency `json:",omitempty"`
	}{
		m.Package.Name, m.Package.Version, targets, m.Dependencies, m.BuildDependencies,
		m.Features, m.MutexFeatures, m.Supports, m.PairedDependencies, m.DevDependencies,
	}
}

// supported 未声明 supports 时默认允许。声明多组条件时组间取或，
// 每组内部的条件全部满足才算命中。
func supported(m *model.Manifest, host, target string, conditions map[string]string) bool {
	if len(m.Supports) == 0 {
		return true
	}
	for _, when := range m.Supports {
		if model.MatchesConditions(when, host, target, conditions) {
			return true
		}
	}
	return false
}

// cleanPath 依据声明目录取得绝对路径，能够解析链接时使用实际位置。
// 这里仅用于识别和合并路径，访问权限及目录边界由使用方检查。
func cleanPath(base, path string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		path = resolved
	}
	return filepath.Abs(path)
}

// relative 优先返回工作区相对路径，跨卷等无法相对化的情况保留原路径，统一改用斜杠。
func relative(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(path)
}

// sortedKeys 排序字符串键以固定工作区遍历和错误报告顺序。
func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// unique 在副本上排序去重，避免修改清单或调用方共享的切片。
func unique(values []string) []string {
	result := append([]string{}, values...)
	slices.Sort(result)
	return slices.Compact(result)
}

// canonical 将内部可序列化的值编码为稳定文本，用于比较选择条件和计算输入摘要。
func canonical(value any) string {
	// 参与求解的字段都有明确的 JSON 编码，且不含自定义序列化方法。
	encoded, _ := json.Marshal(value)
	return string(encoded)
}
