package build

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/model"
)

// dependency 描述构建单元之间的边。public 控制编译接口传播，wholeArchive 要求整库链接，
// componentSelected 标记组件筛选对消费方输入的影响。
type dependency struct {
	unit                 *unit
	public, wholeArchive bool
	componentSelected    bool
}

// unit 表示包中一个具体的目标，已合并平台条件和构建配置。
// 私有编译输入与公开接口分开保存。生成文件、预编译组件和最终路径在后续阶段绑定。
//
// standard 是编译本单元时选定的 C++ 标准，publicStandard 是使用方须满足的最低标准。
// compileFeatures 汇总编译时可见的特性，linkFeatures 按实际链接输入汇总。
// 两组特性分别参与相应动作的缓存键计算。
type unit struct {
	export                              *model.TargetExport
	key, pkg, name, kind, dir, standard string
	nodeID                              string
	packageVersion, packageABI          string
	packageRevision                     int
	licenseFile                         string
	cStandard, debugInfo                string
	optimization, warnings              string
	visibility, subsystem               string
	platformLinkage                     string
	exceptions, rtti, warningsAsErrors  *bool
	sourceTreeSHA256                    string
	sourcePatches                       *model.SourcePatches
	wasi                                *model.WASIPermissions
	linkKey                             string
	publicStandard                      string
	sources, includes, defines          []string
	assets                              []model.Asset
	publicIncludes, publicDefines       []string
	systemLibraries                     []string
	features, compileFeatures           []string
	linkFeatures                        []string
	dependencies                        []dependency
	componentSelection                  []string
	cABI                                *cABIPlan
	configure                           []model.Configure
	pch                                 string
	generatedDir                        string
	headerMap                           map[string]string
	synthesis                           []model.Synthesis
	generators                          []model.Generator
	generatedGroups                     []generatedGroup
	generatedSources                    map[string]generatedSource
	mappedHeaders                       actioncache.ImmutableRoot
	syntheticSources                    map[string]syntheticSource
	cxx                                 bool
	output, importLibrary               string
	prebuilt                            *prebuiltUnit
	runtimeFiles                        []string
	defaultExport                       *bool
}

// plan 聚合一个根目标的可达单元、公共运行库和模块图。units 按依赖先于使用方的次序保存。
type plan struct {
	graph          model.Graph
	root           *unit
	units          []*unit
	profile        model.Profile
	runtime        string
	runtimeLibrary string
	runtimeFile    string
	useCXX, shared bool
	licenseFiles   []string
	modules        *moduleGraph
	moduleProducts map[string]*builtModule
}

// planner 在一次递归展开中缓存已完成的目标，并单独标记当前路径上的目标，
// 以区分共享依赖和依赖环。
type planner struct {
	graph            model.Graph
	target           string
	profile          model.Profile
	dependenciesOnly bool
	units            map[string]*unit
	active           map[string]bool
	order            []*unit
}

// planGraph 从指定根目标出发规划构建，收集运行库需求和许可证。
// 共享库最终进入同一运行目录，因此必须提前检查不同包是否生成同名库。
func planGraph(graph model.Graph, target string, profile model.Profile, dependenciesOnly bool) (*plan, error) {
	root := graph.Nodes[graph.Root]
	if root == nil || root.Manifest == nil {
		return nil, fmt.Errorf("missing build root %q", graph.Root)
	}
	planner := planner{graph: graph, target: target, profile: profile, dependenciesOnly: dependenciesOnly, units: map[string]*unit{}, active: map[string]bool{}}
	rootTarget := planner.findTarget(root, graph.TargetName)
	if rootTarget == nil {
		return nil, fmt.Errorf("TARGET_UNSUPPORTED: %s/%s has no matching target for %s", packageName(root), graph.TargetName, target)
	}
	unit, err := planner.visit(graph.Root, rootTarget)
	if err != nil {
		return nil, err
	}
	p := &plan{graph: graph, root: unit, units: planner.order, profile: profile}
	if !dependenciesOnly && (unit.kind == "bin" || unit.kind == "test") {
		if err := p.bindApplication(rootTarget, target); err != nil {
			return nil, err
		}
	}
	shared := false
	sharedOutputs := map[string]string{}
	licenseDirs := map[string]bool{}
	for _, built := range p.units {
		p.useCXX = p.useCXX || built.cxx
		if built.kind == "sharedlib" {
			// 有明确 C 接口边界的库可以独立管理运行库，不因它是动态库就要求其他单元共用 C++ 运行库。
			shared = shared || !built.cABIBoundary()
			name := built.name
			if model.OSForTarget(target) == "windows" {
				name = strings.ToLower(name)
			}
			if previous, exists := sharedOutputs[name]; exists {
				return nil, fmt.Errorf("RUNTIME_NAME_CONFLICT: %s and %s both produce the shared library %q", previous, built.key, built.name)
			}
			sharedOutputs[name] = built.key
		}
		if built.prebuilt != nil {
			for _, name := range built.prebuilt.component.Licenses {
				p.licenseFiles = append(p.licenseFiles, built.prebuilt.file(name))
			}
		} else if !licenseDirs[built.dir] {
			licenseDirs[built.dir] = true
			files, err := built.licenseSource().files()
			if err != nil {
				return nil, err
			}
			p.licenseFiles = append(p.licenseFiles, files...)
		}
	}
	p.licenseFiles = unique(p.licenseFiles)
	p.shared = shared
	return p, nil
}

// packageName 统一读取工程包与注册表配方的名称，优先使用工程包字段。
func packageName(node *model.Node) string {
	if node.Manifest.Package.Name != "" {
		return node.Manifest.Package.Name
	}
	return node.Manifest.Port.Name
}

// findTarget 在指定节点内按名称和当前特性条件定位目标，不从未启用的分支借用同名目标。
func (b *planner) findTarget(node *model.Node, name string) *model.Target {
	for i := range node.Manifest.Targets {
		target := &node.Manifest.Targets[i]
		if target.Name == name && b.matches(node, target.When) {
			return target
		}
	}
	return nil
}

// matches 用求解时选定的主机、目标、矩阵条件和当前包特性判断分支。
func (b *planner) matches(node *model.Node, when map[string]string) bool {
	return model.MatchesFeatureConditions(when, b.graph.Host, b.target, b.graph.Conditions, node.Features)
}

// library 复用清单层的库类型定义，保持组件选择和构建计划对目标种类的判断一致。
func library(kind string) bool {
	return model.LibraryTarget(kind)
}

// visit 从求解图取得节点，交给同一递归入口处理本地、注册表和 SDK 目标。
func (b *planner) visit(id string, selected *model.Target) (*unit, error) {
	return b.visitNode(id, b.graph.Nodes[id], selected)
}

// visitNode 展开目标及其依赖并计算实际编译接口。活动路径用于检测环，
// 只有依赖处理成功后才把单元加入可复用的结果表和执行顺序。
func (b *planner) visitNode(id string, node *model.Node, selected *model.Target) (*unit, error) {
	key := id + "/" + selected.Name
	// 本地 SDK 的安装位置可以改变。用凭据摘要、包名和目标名识别同一份安装内容。
	if node.Prebuilt != nil && node.Prebuilt.LocalPrefix {
		key = "sdk/" + node.Prebuilt.SHA256 + "/" + packageName(node) + "/" + selected.Name
	}
	if b.active[key] {
		return nil, fmt.Errorf("target dependency cycle at %s", key)
	}
	if previous := b.units[key]; previous != nil {
		return previous, nil
	}
	b.active[key] = true
	defer delete(b.active, key)
	if driver := node.Manifest.Build.Driver; driver != "" && driver != "native" && driver != "header-only" &&
		(driver != "prebuilt" || node.Prebuilt == nil) {
		return nil, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: %s requests build driver %q; use native sources or verified pregenerated inputs", key, driver)
	}
	dir, err := filepath.Abs(node.Dir)
	if err != nil {
		return nil, err
	}
	u := &unit{
		key: key, pkg: packageName(node), name: selected.Name, kind: selected.Kind, dir: dir,
		nodeID:         id,
		licenseFile:    cmp.Or(node.Manifest.Port.LicenseFile, node.Manifest.Package.LicenseFile),
		sourcePatches:  node.SourcePatches,
		wasi:           selected.WASI,
		packageVersion: cmp.Or(node.Manifest.Port.Version, node.Manifest.Package.Version),
		packageABI:     cmp.Or(node.Manifest.Port.ABI, node.Manifest.Package.ABI), packageRevision: node.Manifest.Port.Revision,
		cStandard:        cmp.Or(selected.CStandard, b.profile.CStandard),
		debugInfo:        cmp.Or(selected.DebugInfo, b.profile.DebugInfo),
		optimization:     cmp.Or(selected.Optimization, b.profile.Optimization),
		warnings:         cmp.Or(selected.Warnings, b.profile.Warnings),
		warningsAsErrors: cmp.Or(selected.WarningsAsErrors, b.profile.WarningsAsErrors),
		exceptions:       cmp.Or(selected.Exceptions, b.profile.Exceptions),
		rtti:             cmp.Or(selected.RTTI, b.profile.RTTI),
		visibility:       selected.Visibility,
		subsystem:        selected.Subsystem,
		configure:        selected.Configure,
		defaultExport:    selected.DefaultExport,
		export:           selected.Export,
	}
	// 只有在构建期间保持不可变的目录，才能用整棵源码树的摘要代替逐文件检查。
	if node.SourceTreeImmutable {
		u.sourceTreeSHA256 = node.SourceTreeSHA256
	}
	if u.kind == "lib" {
		u.kind = b.profile.Linkage + "lib"
	}
	if !library(u.kind) && u.kind != "bin" && u.kind != "test" {
		return nil, fmt.Errorf("%s has unsupported target kind %q", key, u.kind)
	}
	if u.subsystem != "" && (u.kind != "bin" || model.OSForTarget(b.target) != "windows") {
		return nil, fmt.Errorf("TARGET_UNSUPPORTED: %s subsystem requires a Windows bin target", key)
	}
	// 多个根计划可能共用同一份清单。合并平台增量前先复制切片和映射，避免修改其他计划的输入。
	selectedSources := slices.Clone(selected.Sources)
	u.assets = slices.Clone(selected.Assets)
	excludedSources := slices.Clone(selected.Exclude)
	privateIncludes := slices.Clone(selected.IncludeDirs)
	u.defines = slices.Clone(selected.Defines)
	u.publicDefines = slices.Clone(selected.PublicDefines)
	u.systemLibraries = slices.Clone(selected.SystemLibraries)
	depends := slices.Clone(selected.Dependencies)
	localPublic := make(map[string]bool, len(selected.LocalDependencies))
	for name, public := range selected.LocalDependencies {
		localPublic[name] = public
	}
	localWhole := make(map[string]bool, len(selected.LocalWholeArchive))
	maps.Copy(localWhole, selected.LocalWholeArchive)
	buildOnlyDeps := make(map[string]string)
	// 先用实际配置补足平台选择条件。构建期的链接方式或配置可以选择已有依赖，
	// 不能凭空把求解图以外的包引入本次链接。
	conditions := model.TargetPlatformConditions(b.graph.Conditions, *selected, b.profile)
	_, legacyLinkage := b.graph.Conditions["linkage"]
	for _, platform := range selected.Platform {
		if model.MatchesFeatureConditions(platform.When, b.graph.Host, b.target, conditions, node.Features) {
			selectedSources = append(selectedSources, platform.Sources...)
			u.assets = append(u.assets, platform.Assets...)
			excludedSources = append(excludedSources, platform.Exclude...)
			privateIncludes = append(privateIncludes, platform.IncludeDirs...)
			u.defines = append(u.defines, platform.Defines...)
			u.publicDefines = append(u.publicDefines, platform.PublicDefines...)
			u.systemLibraries = append(u.systemLibraries, platform.SystemLibraries...)
			depends = append(depends, platform.Dependencies...)
			linkage, profile := platform.When["linkage"], platform.When["profile"]
			if linkage != "" {
				u.platformLinkage = linkage
			}
			if !legacyLinkage && linkage != "" {
				for _, name := range platform.Dependencies {
					buildOnlyDeps[name] = fmt.Sprintf("linkage %q", linkage)
				}
			} else if profile != "" {
				for _, name := range platform.Dependencies {
					buildOnlyDeps[name] = fmt.Sprintf("profile %q", profile)
				}
			}
			for name, public := range platform.LocalDependencies {
				localPublic[name] = localPublic[name] || public
			}
			for name, whole := range platform.LocalWholeArchive {
				localWhole[name] = localWhole[name] || whole
			}
		}
	}
	u.defines = b.profile.PrivateDefines(u.defines, u.publicDefines)
	allowDev := id == b.graph.Root && selected.Kind == "test"
	if node.Prebuilt != nil && node.Prebuilt.LocalPrefix {
		u.dependencies, err = b.localPrebuiltDependencies(node.Prebuilt, u.pkg, u.name)
	} else {
		u.dependencies, err = b.resolveDependencies(id, node, depends, localPublic, localWhole, buildOnlyDeps, selected.Dependencies == nil, allowDev)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	for _, dependency := range u.dependencies {
		if dependency.componentSelected {
			u.componentSelection = append(u.componentSelection, dependency.unit.pkg+"/"+dependency.unit.name)
		}
	}
	u.componentSelection = unique(u.componentSelection)
	u.setFeatureInputs(id, node.Features)
	// 只构建依赖时仍须沿根的出边解析组件，但不读取根的源码或为它加入生成与编译任务。
	if b.dependenciesOnly && id == b.graph.Root {
		b.units[key] = u
		return u, nil
	}
	// 已验证的组件直接提供头文件、库和链接接口。仍需核对本单元与依赖要求的 C++ 标准。
	if node.Prebuilt != nil {
		if err := u.bindPrebuilt(node.Prebuilt, selected, node.Features); err != nil {
			return nil, err
		}
		if u.cxx && node.Prebuilt.Components[u.pkg+"/"+u.name].BinaryABI != nil {
			configured := cmp.Or(selected.CXXStandard, b.profile.CXXStandard)
			minimum := u.publicStandard
			if configured == "" && node.Prebuilt.LocalPrefix {
				configured = u.prebuilt.component.BinaryABI.CXXStandard
			}
			for _, dep := range u.dependencies {
				minimum = newerStandard(minimum, dep.unit.publicStandard)
			}
			if configured == "" && node.Manifest.Build.Driver == "native" {
				minimum = newerStandard(minimum, "c++20")
			}
			u.standard, err = standardFor(minimum, configured)
			if err != nil {
				return nil, err
			}
		}
		b.units[key] = u
		b.order = append(b.order, u)
		return u, nil
	}
	if selected.PCH != "" {
		u.pch, err = resolvePCH(u.dir, selected.PCH)
		if err != nil {
			return nil, fmt.Errorf("PCH_INVALID: %s: %w", key, err)
		}
	}
	u.headerMap, u.synthesis = selected.PublicHeaderMap, selected.Synthesize
	u.generators = selected.Generate
	if len(u.synthesis) != 0 && u.kind != "staticlib" {
		return nil, fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: %s synthesize requires effective static linkage", key)
	}
	u.publicIncludes, err = includeDirs(dir, selected.PublicHeaders)
	if err != nil {
		return nil, fmt.Errorf("%s public headers: %w", key, err)
	}
	u.includes, err = includeDirs(dir, privateIncludes)
	if err != nil {
		return nil, fmt.Errorf("%s includes: %w", key, err)
	}
	// 生成器尚未执行，只能按声明的输出扩展名预判语言和模块要求，
	// 确保完全由生成源码组成的目标也能进入计划。
	generatedSources, requiresModules := false, false
	for _, generator := range u.generators {
		for _, output := range generator.Outputs {
			if !model.GeneratedSource(output) {
				continue
			}
			generatedSources = true
			language := sourceLanguage(output)
			u.cxx = u.cxx || cxxLanguage(language)
			requiresModules = requiresModules || moduleExtension(output)
		}
	}
	if u.kind != "header-only" && (len(selectedSources) != 0 || len(u.synthesis) == 0 && !generatedSources) {
		u.sources, err = sourceFiles(dir, selectedSources, excludedSources)
		if err != nil {
			return nil, fmt.Errorf("%s sources: %w", key, err)
		}
		for _, source := range u.sources {
			language := sourceLanguage(source)
			u.cxx = u.cxx || cxxLanguage(language)
			requiresModules = requiresModules || moduleExtension(source)
		}
	}
	u.cxx = u.cxx || slices.ContainsFunc(u.synthesis, func(source model.Synthesis) bool { return source.Language == "c++" })
	isPort := node.Manifest.Port.Name != ""
	if selected.CABI != nil {
		if err := model.ValidateCABI(u.packageABI, *selected); err != nil {
			return nil, err
		}
		if u.kind == "sharedlib" || !isPort && u.kind == "staticlib" {
			u.cABI, err = planCABI(u, selected.CABI)
			if err != nil {
				return nil, err
			}
		}
	}
	if u.cxx || u.kind == "header-only" {
		if isPort {
			u.publicStandard = node.Manifest.Port.Edition
		} else {
			u.publicStandard = node.Manifest.Package.Edition
			if u.cxx && u.publicStandard == "" && selected.CXXStandard == "" {
				u.publicStandard = "c++20"
			}
		}
		if u.kind == "header-only" {
			u.publicStandard = newerStandard(u.publicStandard, selected.CXXStandard)
		}
		if requiresModules {
			u.publicStandard = newerStandard(u.publicStandard, "c++20")
		}
	}
	// 编译本单元必须满足所有直接依赖的最低标准。
	// 向消费方公开的最低要求只沿公开依赖传播，避免泄漏实现细节。
	minimum := u.publicStandard
	for _, dep := range u.dependencies {
		minimum = newerStandard(minimum, dep.unit.publicStandard)
		if dep.public {
			u.publicStandard = newerStandard(u.publicStandard, dep.unit.publicStandard)
		}
	}
	if u.cxx {
		configured := cmp.Or(selected.CXXStandard, b.profile.CXXStandard)
		if requiresModules && configured != "" && model.CXXLevel(configured) < 2020 {
			return nil, fmt.Errorf("MODULE_UNSUPPORTED: %s module interfaces require C++20 or newer", key)
		}
		if isPort && configured == "" {
			// 默认用于编译配方的语言标准不会自动抬高它对外声明的最低版本。
			minimum = newerStandard(minimum, "c++20")
		}
		u.standard, err = standardFor(minimum, configured)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	b.units[key] = u
	b.order = append(b.order, u)
	return u, nil
}

// resolveDependencies 将依赖名字绑定到包内库或求解图中选中的库组件。
// 排除独立的构建工具和不适用的开发依赖，只对静态库启用整库链接。
func (b *planner) resolveDependencies(id string, node *model.Node, names []string, localPublic, localWhole map[string]bool, buildOnlyDeps map[string]string, includeAll, allowDev bool) ([]dependency, error) {
	var result []dependency
	edges := make(map[string]model.Edge, len(node.Deps))
	hostScope := strings.HasPrefix(id, "host:")
	for _, edge := range node.Deps {
		if edge.BuildOnly || edge.Context == "host" && !hostScope || edge.Dev && !allowDev {
			continue
		}
		other := b.graph.Nodes[edge.ID]
		if other == nil || other.Manifest == nil {
			return nil, fmt.Errorf("missing resolved dependency %q", edge.ID)
		}
		name := edge.Name
		if name == "" {
			name = packageName(other)
		}
		edges[name] = edge
		if includeAll {
			names = append(names, name)
		}
	}
	// 先查找本地库。调用清单校验时已排除同名内外部依赖，因而此处无需猜测来源。
	for _, name := range unique(names) {
		if local := b.findTarget(node, name); local != nil && library(local.Kind) {
			target, err := b.visit(id, local)
			if err != nil {
				return nil, err
			}
			if localWhole[name] && target.kind != "staticlib" {
				return nil, fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: whole-archive requires a static library, but %s has kind %s", target.key, target.kind)
			}
			result = append(result, dependency{unit: target, public: localPublic[name], wholeArchive: localWhole[name]})
			continue
		}
		edge, ok := edges[name]
		// 可选包或平台专用包可能未进入图。若构建配置新选中图外依赖，要指出引入它的条件。
		if !ok { // 可选依赖或仅适用于其他平台的包可能不在当前依赖图中。
			if condition := buildOnlyDeps[name]; condition != "" {
				return nil, fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: %s selects dependency %q outside the resolved graph; select it through ordinary dependencies", condition, name)
			}
			continue
		}
		whole := node.Manifest.Dependencies[name].WholeArchive
		if edge.Dev {
			whole = node.Manifest.DevDependencies[name].WholeArchive
		}
		other := b.graph.Nodes[edge.ID]
		targets, missing := model.SelectDependencyTargets(other.Manifest.Targets, edge.Components, false, func(target model.Target) bool {
			return b.matches(other, target.When)
		})
		if len(targets) == 0 || len(missing) > 0 {
			return nil, fmt.Errorf("TARGET_UNSUPPORTED: dependency %s %s for %s", edge.ID,
				model.ComponentSelectionError(edge.Components, missing), b.target)
		}
		// 组件列表和关闭默认导出都会改变实际消费的库，必须把该选择纳入动作身份。
		componentSelected := len(edge.Components) != 0 || slices.ContainsFunc(other.Manifest.Targets, func(target model.Target) bool {
			return library(target.Kind) && target.DefaultExport != nil && !*target.DefaultExport
		})
		foundStatic := false
		for _, target := range targets {
			u, err := b.visit(edge.ID, &target)
			if err != nil {
				return nil, err
			}
			isStatic := u.kind == "staticlib"
			foundStatic = foundStatic || isStatic
			result = append(result, dependency{
				unit: u, public: edge.Public && !edge.Dev, wholeArchive: whole && isStatic,
				componentSelected: componentSelected,
			})
		}
		if whole && !foundStatic {
			return nil, fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: whole-archive requires a static library in dependency %q", name)
		}
	}
	return result, nil
}

// setFeatureInputs 按可见的编译接口和实际的链接输入分别汇总特性。
// 特性名带包标识，防止不同依赖的同名特性互相抵消。
func (u *unit) setFeatureInputs(packageID string, features []string) {
	if len(features) == 0 && !slices.ContainsFunc(u.dependencies, func(dep dependency) bool {
		return len(dep.unit.compileFeatures) != 0 || len(dep.unit.linkFeatures) != 0
	}) {
		return
	}
	for _, feature := range features {
		u.features = append(u.features, packageID+":"+feature)
	}
	u.compileFeatures = slices.Clone(u.features)
	u.visitCompileDependencies(func(used *unit) {
		u.compileFeatures = append(u.compileFeatures, used.features...)
	})
	u.linkFeatures = slices.Clone(u.features)
	for _, used := range u.linkInputs() {
		u.linkFeatures = append(u.linkFeatures, used.features...)
	}
	slices.Sort(u.compileFeatures)
	slices.Sort(u.linkFeatures)
	u.compileFeatures = slices.Compact(u.compileFeatures)
	u.linkFeatures = slices.Compact(u.linkFeatures)
}

// compilationInterface 区分本地头文件和依赖方提供的系统头文件，
// 以保留搜索优先级和警告策略。
type compilationInterface struct {
	local, system, defines []string
}

// compileInterface 为只需要目录列表的调用方展开编译接口，先返回本地目录，再返回依赖目录。
func (u *unit) compileInterface() (includes, defines []string) {
	inputs := u.compilerInterface()
	return append(inputs.local, inputs.system...), inputs.defines
}

// compilerInterface 汇总本单元全部可见输入和依赖的公开接口。
// 依赖的私有宏、配置头及生成目录不会自动向上传播。
func (u *unit) compilerInterface() compilationInterface {
	inputs := compilationInterface{
		local:   append(append(append(u.generatedIncludeDirs(), u.declaredIncludeDirs(false)...), u.includes...), u.publicHeaderDirs()...),
		defines: append(slices.Clone(u.defines), u.publicDefines...),
	}
	u.visitCompileDependencies(func(used *unit) {
		if dir := used.publicGeneratedDir(); dir != "" {
			inputs.system = append(inputs.system, dir)
		}
		inputs.system = append(inputs.system, used.publicHeaderDirs()...)
		inputs.system = append(inputs.system, used.declaredIncludeDirs(true)...)
		inputs.defines = append(inputs.defines, used.publicDefines...)
	})
	return inputs.unique()
}

// declaredIncludeDirs 收集声明式生成器实际产出头文件的目录，供本单元或外部使用方选择。
func (u *unit) declaredIncludeDirs(publicOnly bool) []string {
	var dirs []string
	for _, group := range u.generatedGroups {
		if len(group.headers) != 0 && (!publicOnly || group.public) {
			dirs = append(dirs, group.root.Path)
		}
	}
	return dirs
}

// publicHeaderDirs 映射头目录优先于包直接导出的目录，允许按公开别名找到对应头文件。
func (u *unit) publicHeaderDirs() []string {
	if u.mappedHeaders.Path != "" {
		return append([]string{u.mappedHeaders.Path}, u.publicIncludes...)
	}
	return u.publicIncludes
}

// unique 保留各项首次出现的顺序。同一目录同时出现在两组时优先保留本地搜索语义。
func (inputs compilationInterface) unique() compilationInterface {
	inputs.local = unique(inputs.local)
	inputs.system = slices.DeleteFunc(unique(inputs.system), func(root string) bool { return slices.Contains(inputs.local, root) })
	inputs.defines = unique(inputs.defines)
	return inputs
}

// includeFlags 将目录类别转换为编译参数，本地目录用 -I，依赖目录用 -isystem。
func (inputs compilationInterface) includeFlags(args []string) []string {
	for _, dir := range inputs.local {
		args = append(args, "-I", dir)
	}
	for _, dir := range inputs.system {
		args = append(args, "-isystem", dir)
	}
	return args
}

// generatedHeader 按公开性把配置头放到不同子目录，避免消费方通过包含路径访问私有配置。
func (u *unit) generatedHeader(config model.Configure) string {
	dir := "private"
	if config.Public {
		dir = "public"
	}
	return filepath.Join(u.generatedDir, dir, filepath.FromSlash(config.Header))
}

// generatedIncludeDirs 仅加入确实会生成配置头的目录，本单元的私有配置排在公开配置之前。
func (u *unit) generatedIncludeDirs() []string {
	if u.generatedDir == "" {
		return nil
	}
	var dirs []string
	if slices.ContainsFunc(u.configure, func(config model.Configure) bool { return !config.Public }) {
		dirs = append(dirs, filepath.Join(u.generatedDir, "private"))
	}
	if dir := u.publicGeneratedDir(); dir != "" {
		dirs = append(dirs, dir)
	}
	return dirs
}

// publicGeneratedDir 当存在公开配置头时才返回可传给消费方的目录，
// 避免空搜索根改变查找结果。
func (u *unit) publicGeneratedDir() string {
	if u.generatedDir == "" || !slices.ContainsFunc(u.configure, func(config model.Configure) bool { return config.Public }) {
		return ""
	}
	return filepath.Join(u.generatedDir, "public")
}

// publicGeneratedHeaders 只列出向下游公开的配置头文件，供依赖方声明实际编译输入。
func (u *unit) publicGeneratedHeaders() []string {
	var paths []string
	if u.generatedDir != "" {
		for _, config := range u.configure {
			if config.Public {
				paths = append(paths, u.generatedHeader(config))
			}
		}
	}
	return paths
}

// generatedHeaders 汇总编译前需要可用的所有生成头，包含本地配置与生成器输出，
// 以及可见依赖的公开部分。
func (u *unit) generatedHeaders() []string {
	var paths []string
	if u.generatedDir != "" {
		for _, config := range u.configure {
			paths = append(paths, u.generatedHeader(config))
		}
	}
	paths = append(paths, u.declaredHeaders(false)...)
	u.visitCompileDependencies(func(used *unit) {
		paths = append(paths, used.publicGeneratedHeaders()...)
		paths = append(paths, used.declaredHeaders(true)...)
	})
	return unique(paths)
}

// declaredHeaders 把生成组内的头文件名还原为实际路径，按公开性控制是否传给其他单元。
func (u *unit) declaredHeaders(publicOnly bool) []string {
	var files []string
	for _, group := range u.generatedGroups {
		if !publicOnly || group.public {
			for _, name := range group.headers {
				files = append(files, filepath.Join(group.root.Path, filepath.FromSlash(name)))
			}
		}
	}
	return files
}

// visitCompileDependencies 访问所有直接依赖，再沿它们的公开边递归。共享库目标只访问一次，
// 私有的间接依赖不会泄漏到下游编译接口。
func (u *unit) visitCompileDependencies(visit func(*unit)) {
	seen := map[*unit]bool{}
	var collect func(*unit)
	collect = func(used *unit) {
		if seen[used] {
			return
		}
		seen[used] = true
		visit(used)
		for _, dep := range used.dependencies {
			if dep.public {
				collect(dep.unit)
			}
		}
	}
	for _, dep := range u.dependencies {
		collect(dep.unit)
	}
}

// linkInputs 按链接器需要的顺序返回库单元。每个提供符号的静态库都放在使用它的单元之后，
// 即使多个分支共同引用它也能保持这个顺序。
func (u *unit) linkInputs() []*unit {
	dependencies := u.linkDependencies()
	result := make([]*unit, len(dependencies))
	for i, dep := range dependencies {
		result[i] = dep.unit
	}
	return result
}

// linkDependencies 逆序访问依赖再反转后序结果，保留独立库的相对顺序。
// 共享库已经消化自身的私有依赖，只有它的公开边需要继续传给下游链接器。
func (u *unit) linkDependencies() []dependency {
	var result []dependency
	seen := map[*unit]bool{}
	whole := map[*unit]bool{}
	var visit func(dependency)
	visit = func(incoming dependency) {
		current := incoming.unit
		// 必须先合并整库链接要求再检查是否访问过。同一静态库的另一路引用可能提出更强的要求。
		if incoming.wholeArchive {
			whole[current] = true
		}
		if seen[current] {
			return
		}
		seen[current] = true
		for i := len(current.dependencies) - 1; i >= 0; i-- {
			dep := current.dependencies[i]
			if current.kind != "sharedlib" || dep.public {
				visit(dep)
			}
		}
		result = append(result, incoming)
	}
	for i := len(u.dependencies) - 1; i >= 0; i-- {
		visit(u.dependencies[i])
	}
	slices.Reverse(result)
	for i := range result {
		result[i].wholeArchive = whole[result[i].unit]
	}
	return result
}

// standardFor 验证显式 C++ 标准不低于所需版本。未配置时使用声明的最低标准，
// 二者都缺省时使用 C++20。
func standardFor(edition, configured string) (string, error) {
	if configured == "" {
		if edition == "" {
			return "c++20", nil
		}
		return edition, nil
	}
	if model.CXXLevel(configured) < model.CXXLevel(edition) {
		return "", fmt.Errorf("C++ standard %s is lower than the required edition %s", configured, edition)
	}
	return configured, nil
}

// newerStandard 按标准对应的年份取较新版本，供多层公开接口合并最低语言要求。
func newerStandard(current, required string) string {
	if model.CXXLevel(required) > model.CXXLevel(current) {
		return required
	}
	return current
}

// licenseSource 将包根目录与显式许可证路径关联，供构建和导出统一收集许可文件。
type licenseSource struct{ dir, declared string }

// licenseSource 从当前单元取得许可证声明和用于解释相对路径的包根。
func (u *unit) licenseSource() licenseSource { return licenseSource{u.dir, u.licenseFile} }

// files 先查找包根目录中常见的许可证文件，再补充显式声明的文件。
// 声明路径逐层检查，拒绝链接、非普通文件和空文件，避免误收包外内容。
func (source licenseSource) files() ([]string, error) {
	dir := source.dir
	entries, err := os.ReadDir(dir)
	if err != nil {
		if source.declared != "" {
			return nil, err
		}
		return nil, nil
	}
	var paths []string
	for _, entry := range entries {
		name := strings.ToUpper(entry.Name())
		base, _, _ := strings.Cut(name, ".")
		if entry.Type().IsRegular() && slices.Contains([]string{"LICENSE", "LICENCE", "COPYING", "NOTICE", "COPYRIGHT"}, base) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	if source.declared != "" {
		file := dir
		if !filepath.IsLocal(filepath.FromSlash(source.declared)) {
			return nil, fmt.Errorf("MANIFEST_INVALID: invalid license-file %q", source.declared)
		}
		parts := strings.Split(source.declared, "/")
		for i, name := range parts {
			file = filepath.Join(file, name)
			info, err := os.Lstat(file)
			if err != nil {
				return nil, fmt.Errorf("license-file %s: %w", source.declared, err)
			}
			if i < len(parts)-1 && !info.IsDir() || i == len(parts)-1 && (!info.Mode().IsRegular() || info.Size() == 0) {
				return nil, fmt.Errorf("MANIFEST_INVALID: expected a regular, non-empty license-file below the package root: %s", file)
			}
		}
		if !slices.Contains(paths, file) {
			paths = append(paths, file)
		}
	}
	return paths, nil
}

// unique 去重时保留首次出现的顺序，避免排序改变头文件查找或链接器解析顺序。
func unique[T comparable](values []T) []T {
	result := make([]T, 0, len(values))
	seen := make(map[T]bool, len(values))
	for _, value := range values {
		if !seen[value] {
			result = append(result, value)
			seen[value] = true
		}
	}
	return result
}
