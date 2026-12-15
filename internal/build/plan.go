package build

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/model"
)

type dependency struct {
	unit                 *unit
	public, wholeArchive bool
	componentSelected    bool
}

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

type planner struct {
	graph            model.Graph
	target           string
	profile          model.Profile
	dependenciesOnly bool
	units            map[string]*unit
	active           map[string]bool
	order            []*unit
}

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

func packageName(node *model.Node) string {
	if node.Manifest.Package.Name != "" {
		return node.Manifest.Package.Name
	}
	return node.Manifest.Port.Name
}

func (b *planner) findTarget(node *model.Node, name string) *model.Target {
	for i := range node.Manifest.Targets {
		target := &node.Manifest.Targets[i]
		if target.Name == name && b.matches(node, target.When) {
			return target
		}
	}
	return nil
}

func (b *planner) matches(node *model.Node, when map[string]string) bool {
	return model.MatchesFeatureConditions(when, b.graph.Host, b.target, b.graph.Conditions, node.Features)
}

func library(kind string) bool {
	return model.LibraryTarget(kind)
}

func (b *planner) visit(id string, selected *model.Target) (*unit, error) {
	return b.visitNode(id, b.graph.Nodes[id], selected)
}

func (b *planner) visitNode(id string, node *model.Node, selected *model.Target) (*unit, error) {
	key := id + "/" + selected.Name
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
	if b.dependenciesOnly && id == b.graph.Root {
		b.units[key] = u
		return u, nil
	}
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
			// The compilation default is not part of the port's public minimum.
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
		if !ok { // An optional or platform-specific package can be absent from the graph.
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

type compilationInterface struct {
	local, system, defines []string
}

func (u *unit) compileInterface() (includes, defines []string) {
	inputs := u.compilerInterface()
	return append(inputs.local, inputs.system...), inputs.defines
}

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

func (u *unit) declaredIncludeDirs(publicOnly bool) []string {
	var dirs []string
	for _, group := range u.generatedGroups {
		if len(group.headers) != 0 && (!publicOnly || group.public) {
			dirs = append(dirs, group.root.Path)
		}
	}
	return dirs
}

func (u *unit) publicHeaderDirs() []string {
	if u.mappedHeaders.Path != "" {
		return append([]string{u.mappedHeaders.Path}, u.publicIncludes...)
	}
	return u.publicIncludes
}

func (inputs compilationInterface) unique() compilationInterface {
	inputs.local = unique(inputs.local)
	inputs.system = slices.DeleteFunc(unique(inputs.system), func(root string) bool { return slices.Contains(inputs.local, root) })
	inputs.defines = unique(inputs.defines)
	return inputs
}

func (inputs compilationInterface) includeFlags(args []string) []string {
	for _, dir := range inputs.local {
		args = append(args, "-I", dir)
	}
	for _, dir := range inputs.system {
		args = append(args, "-isystem", dir)
	}
	return args
}

func (u *unit) generatedHeader(config model.Configure) string {
	dir := "private"
	if config.Public {
		dir = "public"
	}
	return filepath.Join(u.generatedDir, dir, filepath.FromSlash(config.Header))
}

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

func (u *unit) publicGeneratedDir() string {
	if u.generatedDir == "" || !slices.ContainsFunc(u.configure, func(config model.Configure) bool { return config.Public }) {
		return ""
	}
	return filepath.Join(u.generatedDir, "public")
}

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

// Visit providers in reverse order so reversing the resulting postorder places every
// archive after all of the consumers that can reference it, even in a diamond.
func (u *unit) linkInputs() []*unit {
	dependencies := u.linkDependencies()
	result := make([]*unit, len(dependencies))
	for i, dep := range dependencies {
		result[i] = dep.unit
	}
	return result
}

func (u *unit) linkDependencies() []dependency {
	var result []dependency
	seen := map[*unit]bool{}
	whole := map[*unit]bool{}
	var visit func(dependency)
	visit = func(incoming dependency) {
		current := incoming.unit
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

func newerStandard(current, required string) string {
	if model.CXXLevel(required) > model.CXXLevel(current) {
		return required
	}
	return current
}

type licenseSource struct{ dir, declared string }

func (u *unit) licenseSource() licenseSource { return licenseSource{u.dir, u.licenseFile} }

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
