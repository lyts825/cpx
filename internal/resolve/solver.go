package resolve

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/model"
	"cpx/internal/registry"
	"github.com/Masterminds/semver/v3"
)

// packageKey 按用途和名称划分求解变量。主机工具与目标库即使同名，也能分别选择版本。
type packageKey struct {
	context string
	name    string
}

// choice 表示一个候选。rank 是当前变量候选表中的编号，id 标识具体来源和版本。
// 注册表候选可先只有索引记录，选中前再加载配方。
type choice struct {
	rank          int
	id            string
	source        string
	version       string
	local         *localPackage
	direct        *registry.DirectPackage
	snapshot      *registry.Snapshot
	versionRecord registry.Version
	recipe        *registry.Recipe
	prefix        *model.PrebuiltPackage
	manifest      *model.Manifest
}

// nodeID 为主机侧的节点增加前缀，防止转换为构建图时与同一来源的目标节点相互覆盖。
func (c *choice) nodeID(key packageKey) string {
	if key.context == "host" {
		return "host:" + c.id
	}
	return c.id
}

// requirement 记录从父包到子包的一次请求。original 用于解释原始约束，
// version 保存覆盖后实际参与筛选的约束。
// 依赖路径和特性来源还会用于构造冲突说明。
type requirement struct {
	parent           packageKey
	child            packageKey
	alias            string
	source           string
	original         string
	version          string
	features         []string
	components       []string
	public           bool
	dev              bool
	buildOnly        bool
	override         string
	path             string
	featureDependent bool
}

// pairing 关联同一父包启用的主机工具与目标库，使求解器能一起约束两端版本。
type pairing struct {
	parent       packageKey
	host, target packageKey
	path         string
}

// solutionState 是从当前候选组合推导出的图。requirements 按子包聚合请求，
// edges 按父包记录出边，
// 便于分别计算特性并集和生成最终依赖关系。
type solutionState struct {
	root         packageKey
	requirements map[packageKey][]requirement
	edges        map[packageKey][]requirement
	features     map[packageKey][]string
	targets      map[packageKey]map[string]bool
	artifacts    map[packageKey]*model.PrebuiltArtifact
	prebuilt     map[packageKey]*model.PrebuiltPackage
	paths        map[packageKey]string
	pairs        []pairing
}

// solver 负责一个求解任务。多个任务可共用已核验的来源数据，
// 但候选编号和推导规则属于本次求解。
// pinned 强制重放，preferred 只影响可行候选的选择顺序。
type solver struct {
	workspace       *workspace
	store           *registry.Store
	job             job
	snapshots       map[string]*registry.Snapshot
	recipes         map[string]*registry.Recipe
	directs         map[string]*registry.DirectPackage
	directRequests  map[string]registry.DirectRequest
	constraints     map[string]*semver.Constraints
	versions        map[string]*semver.Version
	pinned          *lockFile
	previous        *lockFile
	preferred       map[packageKey]string
	upgradePackages map[string]bool
	catalogs        map[packageKey]*candidateCatalog
	staticRules     map[dependencyRule]bool
	defaultRegistry string
	metrics         solveMetrics
}

// unavailableMetadata 标记无法取得求解所需元数据的错误。
// 缺少可信输入时不能推断某个版本不可用后继续试选。
type unavailableMetadata struct{ error }

// Unwrap 使调用方仍能识别原始的注册表或锁文件错误。
func (e unavailableMetadata) Unwrap() error { return e.error }

// graphConflict 标记由当前候选组合引起的失败，保留出错的包，供冲突学习确定应排除的选择。
type graphConflict struct {
	key packageKey
	err error
}

// Error 沿用引起冲突的原始诊断，避免重复添加包路径。
func (e graphConflict) Error() string { return e.err.Error() }

// solve 以固定根包为起点初始化一次求解，缓存本次使用的版本、约束和候选编号。
// 发生错误时补充求解域和主机、目标信息。
func (s *solver) solve() (map[packageKey]*choice, *solutionState, error) {
	root := packageKey{"target", s.job.root.manifest.Package.Name}
	// 仅提供可执行程序的工程无法充当库。给它独立的工作区标识，
	// 允许应用与外部依赖同名。能提供库的根包仍按名称和用途共享求解变量。
	if !slices.ContainsFunc(s.job.root.manifest.Targets, func(t model.Target) bool {
		return model.LibraryTarget(t.Kind)
	}) {
		root.name = s.job.root.id
	}
	s.constraints = make(map[string]*semver.Constraints)
	s.versions = make(map[string]*semver.Version)
	s.catalogs = make(map[packageKey]*candidateCatalog)
	s.directRequests = make(map[string]registry.DirectRequest)
	s.staticRules = make(map[dependencyRule]bool)
	initial := &choice{id: s.job.root.id, source: s.job.root.dir, version: s.job.root.manifest.Package.Version,
		local: s.job.root, manifest: s.job.root.manifest}
	s.catalog(root).add(initial.source, []*choice{initial})
	p := newPubgrub()
	p.assign(versionTerm{root, exactVersion(initial.rank), true}, nil, initial)
	nodes, state, err := s.solveGraph(p, root)
	s.metrics = p.metrics
	if err != nil {
		return nil, nil, fmt.Errorf("%s (host=%s target=%s): %w", s.job.domain, s.job.row.Host, s.job.row.Target, err)
	}
	return nodes, state, nil
}

// solveGraph 在约束传播、依赖图推导和候选选择之间循环。冲突可通过学习新约束回退，
// 只有冲突无法消解或基础元数据出错时才结束求解并报错。
func (s *solver) solveGraph(p *pubgrub, root packageKey) (map[packageKey]*choice, *solutionState, error) {
	for {
		if contradiction := p.propagate(); contradiction != nil {
			if failure := p.resolve(contradiction); failure != nil {
				return nil, nil, failure.diagnostic()
			}
			continue
		}

		// 选择改变后重新推导可见依赖。即使特性检查失败，也先把已发现的依赖规则交给求解器，
		// 让失败仅排除真正触发它的候选组合。
		state, err := s.derive(p.selected, root)
		var branch graphConflict
		if err != nil && !errors.As(err, &branch) {
			return nil, nil, err
		}
		if err := s.addRequirements(p, state); err != nil {
			return nil, nil, err
		}
		if branch.err != nil {
			p.add(&incompatibility{terms: introduction(state, p.selected, branch.key, true), err: branch.err})
			continue
		}
		// 新规则可能把候选集合缩到单个版本或空集，做下一次决策前必须再次传播。
		if contradiction := p.propagate(); contradiction != nil {
			if failure := p.resolve(contradiction); failure != nil {
				return nil, nil, failure.diagnostic()
			}
			continue
		}
		keys := orderedPackages(state.requirements)
		key, candidate := s.nextChoice(p, keys)
		if candidate == nil {
			// 局部条件都满足后再检查整张图。无法缩小到单一原因时，
			// 只排除当前完整组合，其他版本组合仍可继续尝试。
			if err := s.validateGraph(p.selected, state); err != nil {
				var all []versionTerm
				for _, key := range orderedPackages(p.selected) {
					all = append(all, versionTerm{key, exactVersion(p.selected[key].rank), true})
				}
				p.add(&incompatibility{terms: all, err: err})
				continue
			}
			return p.selected, state, nil
		}
		if err := s.loadCandidate(candidate, state.paths[key]); err != nil {
			return nil, nil, err
		}
		host, target := s.platform(key)
		if !supported(candidate.manifest, host, target, s.job.row.Conditions) {
			err := fmt.Errorf("TARGET_UNSUPPORTED: %s: %s has no supported library or host tool for %s", state.paths[key], candidate.id, target)
			p.add(&incompatibility{terms: []versionTerm{{key, exactVersion(candidate.rank), true}}, err: err})
			continue
		}
		p.decide(key, candidate)
		if candidate.local != nil && len(s.upgradePackages) == 0 {
			s.decideForcedLocals(p, keys)
		}
	}
}

// decideForcedLocals 批量选择传播后只剩一个候选的本地依赖，下一轮可一次推导它们的出边。
// 每次选择仍分别记入决策记录，便于回退。这里不提前下载配方，也不猜测其他来源。
func (s *solver) decideForcedLocals(p *pubgrub, keys []packageKey) {
	for _, key := range keys {
		if p.selected[key] != nil {
			continue
		}
		domain := p.remaining(key)
		if len(domain) != 1 || domain[0].lo < 1 || domain[0].hi != domain[0].lo+1 {
			continue
		}
		choices := s.catalog(key).choices
		if domain[0].lo > len(choices) {
			continue
		}
		candidate := choices[domain[0].lo-1]
		if candidate.local == nil || candidate.snapshot != nil || candidate.direct != nil || candidate.manifest == nil {
			continue
		}
		host, target := s.platform(key)
		if supported(candidate.manifest, host, target, s.job.row.Conditions) {
			p.decide(key, candidate)
		}
	}
}

// nextChoice 首先处理定向升级的包，其余优先选可行候选最少的包，让潜在冲突尽早暴露。
// 同一包内部的候选优先级由 betterChoice 决定。
func (s *solver) nextChoice(p *pubgrub, keys []packageKey) (packageKey, *choice) {
	var next packageKey
	var preferred *choice
	least := 0
	for _, key := range keys {
		if p.selected[key] != nil {
			continue
		}
		domain := p.remaining(key)
		var best *choice
		count := 0
		for _, candidate := range s.catalog(key).choices {
			if !domain.contains(candidate.rank) {
				continue
			}
			count++
			if best == nil || s.betterChoice(key, candidate, best) {
				best = candidate
			}
		}
		if best != nil && s.upgradePackages[key.name] {
			return key, best
		}
		if best != nil && (preferred == nil || count < least) {
			next, preferred, least = key, best, count
		}
	}
	return next, preferred
}

// validateGraph 在特性集合稳定后逐条核验请求的组件，为纯预编译包固定唯一变体，
// 最后检查依赖环。
func (s *solver) validateGraph(selected map[packageKey]*choice, state *solutionState) error {
	for _, key := range orderedPackages(state.requirements) {
		if key == state.root {
			continue
		}
		chosen := selected[key]
		if chosen == nil {
			return conflict(key, state.requirements[key])
		}
		host, target := s.platform(key)
		if err := checkDependencyTargets(chosen, state.requirements[key], key.context, target, func(t model.Target) bool {
			return model.MatchesFeatureConditions(t.When, host, target, s.job.row.Conditions, state.features[key])
		}); err != nil {
			return err
		}
		if chosen.manifest.Build.Driver == "prebuilt" {
			artifact, err := chosen.manifest.SelectPrebuiltArtifact(host, target, s.job.row.Conditions, state.features[key])
			if err != nil {
				return fmt.Errorf("%s: %w", state.paths[key], err)
			}
			if state.artifacts == nil {
				state.artifacts = make(map[packageKey]*model.PrebuiltArtifact)
			}
			state.artifacts[key] = artifact
		}
	}
	return checkCycles(state)
}

// platform 将主机工具的产物平台也设为主机，
// 避免交叉编译时按目标平台筛掉需要在本机运行的工具。
func (s *solver) platform(key packageKey) (host, target string) {
	if key.context == "host" {
		return s.job.row.Host, s.job.row.Host
	}
	return s.job.row.Host, s.job.row.Target
}

// snapshot 在同一轮求解中复用注册表快照。锁定的稀疏来源按锁内版本及证明重建，
// 其他锁定来源按摘要打开，普通刷新才读取当前快照。
func (s *solver) snapshot(name string) (*registry.Snapshot, error) {
	if snapshot := s.snapshots[name]; snapshot != nil {
		return snapshot, nil
	}
	var snapshot *registry.Snapshot
	var err error
	if s.pinned != nil {
		pin := s.pinned.snapshot(name)
		if pin == nil {
			return nil, fmt.Errorf("LOCK_INVALID: missing registry snapshot for %q", name)
		}
		if pin.Kind == registry.SparseKind {
			var versions []registry.Version
			for _, record := range s.pinned.Packages {
				if !strings.HasPrefix(record.ID, name+"/") {
					continue
				}
				version, err := record.version(name)
				if err != nil {
					return nil, err
				}
				versions = append(versions, version)
			}
			snapshot, err = s.store.LockedSparseSnapshotWithProofs(*pin, versions)
		} else {
			snapshot, err = s.store.Snapshot(name, pin.SHA256)
		}
	} else {
		snapshot, err = s.store.Snapshot(name, "")
	}
	if err != nil {
		return nil, err
	}
	// 旧锁记录了签名来源时，刷新也不能悄悄退回未签名的元数据。
	if s.previous != nil {
		if prior := s.previous.snapshot(name); prior != nil && prior.Signed && !snapshot.Signed {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %q previously used signed metadata and now presents an unsigned snapshot", name)
		}
	}
	s.snapshots[name] = snapshot
	return snapshot, nil
}

// parsedVersion 缓存严格语义版本的解析结果，包括无法解析时的 nil，避免重复检查同一候选。
func (s *solver) parsedVersion(version string) *semver.Version {
	v, found := s.versions[version]
	if !found {
		v, _ = semver.StrictNewVersion(version)
		s.versions[version] = v
	}
	return v
}

// versionAllowed 只在候选版本和请求约束都能解析且满足约束时接受该版本。
func (s *solver) versionAllowed(version, req string) bool {
	v := s.parsedVersion(version)
	constraints, err := s.constraint(req)
	return v != nil && err == nil && constraints.Check(v)
}

// constraint 把缺省版本条件归一为通配约束，复用已解析的约束对象。
func (s *solver) constraint(req string) (*semver.Constraints, error) {
	if req == "" {
		req = "*"
	}
	if constraints := s.constraints[req]; constraints != nil {
		return constraints, nil
	}
	constraints, err := semver.NewConstraint(req)
	if err == nil {
		s.constraints[req] = constraints
	}
	return constraints, err
}

// requirement 从声明生成求解器使用的依赖边。先继承工作区声明，再应用根级覆盖，
// 路径始终相对于提供该来源的目录解释，并保留原请求用于诊断。
func (s *solver) requirement(key packageKey, current *choice, alias string, dep model.Dependency, context string, features []string, path string) (requirement, error) {
	dir := current.dependencyDirectory()
	archiveRoot, archiveOwner := current.archiveProject()
	if archiveRoot != "" && dep.Workspace {
		return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: an authenticated archive dependency cannot inherit the consumer workspace configuration", path)
	}
	dep, dir = s.workspace.inherit(alias, dep, dir)
	input, dir, overridden := s.workspace.override(alias, dep, dir)
	source := input.Registry
	if input.Prefix != "" {
		if archiveRoot != "" || current.local == nil || dir == "" {
			return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: SDK prefixes must be declared by the consumer workspace", path)
		}
		location, err := cleanPath(dir, input.Prefix)
		if err != nil {
			return requirement{}, err
		}
		source = prefixSource + location
	} else if input.URL != "" {
		source = s.directSource(alias, input, dir)
	} else if input.Path != "" {
		if dir == "" {
			return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: published recipe has workspace-relative path %q", path, input.Path)
		}
		var err error
		// 归档内部的路径依赖限制在所属源码树中。只有消费方显式覆盖了路径，
		// 才改用工作区的路径解析规则。
		if archiveRoot != "" && s.workspace.manifest.Overrides[alias].Path == "" {
			source, err = s.archivedPath(archiveRoot, archiveOwner, dir, input.Path)
		} else {
			source, err = cleanPath(dir, input.Path)
			if err == nil && s.workspace.locals[source] == nil {
				s.workspace.loadPath(dir, input.Path)
			}
		}
		if err != nil {
			return requirement{}, err
		}
	}
	if source == "" {
		var err error
		// 重放锁时从已选包标识还原注册表，不能让本机默认源改变旧锁的来源。
		if s.pinned != nil {
			id := s.preferred[packageKey{context, alias}]
			var found bool
			source, _, found = strings.Cut(id, "/")
			if !found || !model.ValidName(source) {
				return requirement{}, unavailableMetadata{fmt.Errorf("LOCK_INVALID: %s has no locked registry source for %q", path, alias)}
			}
		} else {
			if s.defaultRegistry == "" {
				s.defaultRegistry, err = s.store.DefaultSource()
			}
			source = s.defaultRegistry
		}
		if err != nil {
			return requirement{}, unavailableMetadata{fmt.Errorf("%s: %w", path, err)}
		}
	}
	if input.Version != "" {
		if _, err := s.constraint(input.Version); err != nil {
			return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: invalid version constraint %q: %w", path, input.Version, err)
		}
	}
	// 诊断中的直连来源用摘要代替地址，本地绝对路径尽量转换为工作区相对路径。
	override := ""
	if overridden {
		location := source
		if input.URL != "" {
			location = directPrefix + input.SHA256
		} else if filepath.IsAbs(location) {
			location = relative(s.workspace.root, location)
		}
		override = "workspace.overrides." + alias + " -> " + location + "@" + versionDisplay(input.Version)
	}
	return requirement{
		parent: key, child: packageKey{context, alias}, alias: alias,
		source: source, original: versionDisplay(dep.Version), version: input.Version, public: dep.Public,
		features: unique(append(slices.Clone(dep.Features), features...)), components: dep.Components,
		override: override, path: path,
	}, nil
}

// versionDisplay 将省略的版本显示为通配符，使诊断文本与求解时的约束一致。
func versionDisplay(version string) string {
	if version == "" {
		return "*"
	}
	return version
}

// packageID 把注册表、包名、上游版本和配方修订组合成可精确重放的包标识。
func packageID(source string, version registry.Version) string {
	return fmt.Sprintf("%s/%s@%s#%d", source, version.Name, version.Version, version.Revision)
}

// conflict 按路径长度和字典序列出共同导致冲突的请求，保留特性要求及工作区覆盖记录。
func conflict(key packageKey, reqs []requirement) error {
	ordered := slices.Clone(reqs)
	slices.SortFunc(ordered, func(a, b requirement) int {
		if order := strings.Count(a.path, " -> ") - strings.Count(b.path, " -> "); order != 0 {
			return order
		}
		return strings.Compare(a.path, b.path)
	})
	var details []string
	for _, req := range ordered {
		item := fmt.Sprintf("%s requires %s", req.path, versionDisplay(req.version))
		if len(req.features) > 0 {
			item += " with features " + strings.Join(req.features, ", ")
		}
		if req.override != "" {
			item += " (" + req.override + ")"
		}
		details = append(details, item)
	}
	return fmt.Errorf("VERSION_CONFLICT: %s (%s): %s", key.name, key.context, strings.Join(details, "; "))
}

// orderedPackages 按上下文和名称固定遍历顺序，使相同输入的决策次序与诊断可复现。
func orderedPackages[V any](entries map[packageKey]V) []packageKey {
	keys := make([]packageKey, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b packageKey) int {
		if order := strings.Compare(a.context, b.context); order != 0 {
			return order
		}
		return strings.Compare(a.name, b.name)
	})
	return keys
}
