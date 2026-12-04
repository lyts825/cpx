package build

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/model"
)

type dependency struct {
	unit   *unit
	public bool
}

type unit struct {
	key, pkg, name, kind, dir, standard string
	packageVersion, packageABI          string
	packageRevision                     int
	cStandard, debugInfo                string
	sourceTreeSHA256                    string
	publicStandard                      string
	sources, includes, defines          []string
	publicIncludes, publicDefines       []string
	systemLibraries                     []string
	frameworkFlags                      []string
	features, compileFeatures           []string
	linkFeatures                        []string
	dependencies                        []dependency
	cABI                                *cABIPlan
	configure                           *model.Configure
	generatedDir                        string
	cxx                                 bool
	output, importLibrary               string
}

type plan struct {
	root           *unit
	units          []*unit
	profile        model.Profile
	runtime        string
	runtimeLibrary string
	runtimeFile    string
	useCXX, shared bool
	licenseFiles   []string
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
	p := &plan{root: unit, units: planner.order, profile: profile}
	shared := false
	sharedOutputs := map[string]string{}
	licenseDirs := map[string]bool{}
	for _, built := range p.units {
		p.useCXX = p.useCXX || built.cxx
		if built.kind == "sharedlib" {
			shared = shared || built.cABI == nil
			name := built.name
			if model.OSForTarget(target) == "windows" || model.OSForTarget(target) == "macos" {
				name = strings.ToLower(name)
			}
			if previous, exists := sharedOutputs[name]; exists {
				return nil, fmt.Errorf("RUNTIME_NAME_CONFLICT: %s and %s both produce the shared library %q", previous, built.key, built.name)
			}
			sharedOutputs[name] = built.key
		}
		if !licenseDirs[built.dir] {
			licenseDirs[built.dir] = true
			p.licenseFiles = append(p.licenseFiles, licenses(built.dir)...)
		}
	}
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
	return kind == "staticlib" || kind == "sharedlib" || kind == "lib" || kind == "header-only"
}

func (b *planner) visit(id string, selected *model.Target) (*unit, error) {
	node := b.graph.Nodes[id]
	key := id + "/" + selected.Name
	if b.active[key] {
		return nil, fmt.Errorf("target dependency cycle at %s", key)
	}
	if previous := b.units[key]; previous != nil {
		return previous, nil
	}
	b.active[key] = true
	defer delete(b.active, key)
	if driver := node.Manifest.Build.Driver; driver != "" && driver != "native" && driver != "header-only" {
		return nil, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: %s requests build driver %q; use native sources or verified pregenerated inputs", key, driver)
	}
	dir, err := filepath.Abs(node.Dir)
	if err != nil {
		return nil, err
	}
	u := &unit{
		key: key, pkg: packageName(node), name: selected.Name, kind: selected.Kind, dir: dir,
		packageVersion: cmp.Or(node.Manifest.Port.Version, node.Manifest.Package.Version),
		packageABI:     node.Manifest.Port.ABI, packageRevision: node.Manifest.Port.Revision,
		cStandard: cmp.Or(selected.CStandard, b.profile.CStandard),
		debugInfo: cmp.Or(selected.DebugInfo, b.profile.DebugInfo),
		configure: selected.Configure,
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
	selectedSources := slices.Clone(selected.Sources)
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
	for _, platform := range selected.Platform {
		if b.matches(node, platform.When) {
			selectedSources = append(selectedSources, platform.Sources...)
			excludedSources = append(excludedSources, platform.Exclude...)
			privateIncludes = append(privateIncludes, platform.IncludeDirs...)
			u.defines = append(u.defines, platform.Defines...)
			u.publicDefines = append(u.publicDefines, platform.PublicDefines...)
			u.systemLibraries = append(u.systemLibraries, platform.SystemLibraries...)
			depends = append(depends, platform.Dependencies...)
			for name, public := range platform.LocalDependencies {
				localPublic[name] = localPublic[name] || public
			}
		}
	}
	u.dependencies, err = b.resolveDependencies(id, node, depends, localPublic, selected.Dependencies == nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	u.setFeatureInputs(id, node.Features)
	if b.dependenciesOnly && id == b.graph.Root {
		b.units[key] = u
		return u, nil
	}
	u.publicIncludes, err = includeDirs(dir, selected.PublicHeaders)
	if err != nil {
		return nil, fmt.Errorf("%s public headers: %w", key, err)
	}
	u.includes, err = includeDirs(dir, privateIncludes)
	if err != nil {
		return nil, fmt.Errorf("%s includes: %w", key, err)
	}
	if u.kind != "header-only" {
		u.sources, err = sourceFiles(dir, selectedSources, excludedSources)
		if err != nil {
			return nil, fmt.Errorf("%s sources: %w", key, err)
		}
		for _, source := range u.sources {
			u.cxx = u.cxx || sourceLanguage(source) == "c++"
		}
	}
	if selected.CABI != nil {
		if err := model.ValidateCABI(node.Manifest.Port.ABI, *selected); err != nil {
			return nil, err
		}
		if u.kind == "sharedlib" {
			u.cABI, err = planCABI(u, selected.CABI)
			if err != nil {
				return nil, err
			}
		}
	}
	isPort := node.Manifest.Port.Name != ""
	if u.cxx || u.kind == "header-only" {
		if isPort {
			u.publicStandard = node.Manifest.Port.Edition
		} else {
			u.publicStandard = node.Manifest.Package.Edition
			if u.cxx && u.publicStandard == "" {
				u.publicStandard = "c++20"
			}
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
		if isPort && b.profile.CXXStandard == "" {
			// The compilation default is not part of the port's public minimum.
			minimum = newerStandard(minimum, "c++20")
		}
		u.standard, err = standardFor(minimum, b.profile.CXXStandard)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	b.units[key] = u
	b.order = append(b.order, u)
	return u, nil
}

func (b *planner) resolveDependencies(id string, node *model.Node, names []string, localPublic map[string]bool, includeAll bool) ([]dependency, error) {
	var result []dependency
	edges := make(map[string]model.Edge, len(node.Deps))
	for _, edge := range node.Deps {
		if edge.Context == "host" {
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
			result = append(result, dependency{unit: target, public: localPublic[name]})
			continue
		}
		edge, ok := edges[name]
		if !ok { // An optional or platform-specific package can be absent from the graph.
			continue
		}
		other := b.graph.Nodes[edge.ID]
		found := false
		for i := range other.Manifest.Targets {
			target := &other.Manifest.Targets[i]
			if library(target.Kind) && b.matches(other, target.When) {
				found = true
				u, err := b.visit(edge.ID, target)
				if err != nil {
					return nil, err
				}
				result = append(result, dependency{unit: u, public: edge.Public})
			}
		}
		if !found {
			return nil, fmt.Errorf("TARGET_UNSUPPORTED: dependency %s has no library target for %s", edge.ID, b.target)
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

func (u *unit) compileInterface() (includes, defines []string) {
	if u.generatedDir != "" {
		includes = append(includes, u.generatedDir)
	}
	includes = append(append(includes, u.includes...), u.publicIncludes...)
	defines = append(slices.Clone(u.defines), u.publicDefines...)
	u.visitCompileDependencies(func(used *unit) {
		if header := used.publicGeneratedHeader(); header != "" {
			includes = append(includes, filepath.Dir(header))
		}
		includes = append(includes, used.publicIncludes...)
		defines = append(defines, used.publicDefines...)
	})
	return unique(includes), unique(defines)
}

func (u *unit) publicGeneratedHeader() string {
	if u.configure == nil || !u.configure.Public || u.generatedDir == "" {
		return ""
	}
	return filepath.Join(u.generatedDir, u.configure.Header)
}

func (u *unit) generatedHeaders() []string {
	var paths []string
	if u.generatedDir != "" {
		paths = append(paths, filepath.Join(u.generatedDir, u.configure.Header))
	}
	u.visitCompileDependencies(func(used *unit) {
		if header := used.publicGeneratedHeader(); header != "" {
			paths = append(paths, header)
		}
	})
	return unique(paths)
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
	var result []*unit
	seen := map[*unit]bool{}
	var visit func(*unit)
	visit = func(current *unit) {
		if seen[current] {
			return
		}
		seen[current] = true
		for i := len(current.dependencies) - 1; i >= 0; i-- {
			dep := current.dependencies[i]
			if current.kind != "sharedlib" || dep.public {
				visit(dep.unit)
			}
		}
		result = append(result, current)
	}
	for i := len(u.dependencies) - 1; i >= 0; i-- {
		visit(u.dependencies[i].unit)
	}
	slices.Reverse(result)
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

func licenses(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var paths []string
	for _, entry := range entries {
		name := strings.ToUpper(entry.Name())
		base, _, _ := strings.Cut(name, ".")
		if entry.Type().IsRegular() && slices.Contains([]string{"LICENSE", "LICENCE", "COPYING", "NOTICE", "COPYRIGHT"}, base) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths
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
