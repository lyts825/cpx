package resolve

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"cpx/internal/model"
	"cpx/internal/registry"
)

// BuildCommit publishes the new resolution and activates its build view under
// the same workspace write lease. A nil activation publishes only the lock.
type BuildCommit func(activate func() error) error

type Options struct {
	Target            string
	RegistryDir       string
	CacheDir          string
	Profile           string
	Locked            bool
	Features          []string
	AllFeatures       bool
	NoDefaultFeatures bool
	Conditions        map[string]string
	WorkspacePackage  string
	Upgrade           bool
	UpgradePackage    string
	HoldSource        func(release func() error)
	// DeferLockWrite lets native commands publish a newly solved lock after their
	// work succeeds. The commit rechecks the workspace under its write lease.
	DeferLockWrite    func(commit BuildCommit)
	forgetPreferences map[string]bool
}

type resolved struct {
	job   job
	nodes map[packageKey]*choice
	state *solutionState
}

type projectAction int

const (
	buildProject projectAction = iota
	inspectProject
	refreshProject
	addDependency
	removeDependency
)

// Project resolves the active host/target graphs and prepares verified sources.
func Project(root string, opt Options) ([]model.Graph, error) {
	return run(root, opt, buildProject, dependencyMutation{})
}

// Inspect resolves the active graphs without changing the project manifest or
// lock file. A patched package also verifies its effective source tree.
func Inspect(root string, opt Options) ([]model.Graph, error) {
	return run(root, opt, inspectProject, dependencyMutation{})
}

// Refresh updates all declared solutions without preparing source objects.
func Refresh(root string, opt Options) error {
	_, err := run(root, opt, refreshProject, dependencyMutation{})
	return err
}

// Add solves the entire matrix against an edited manifest before publishing the
// manifest and lock file together.
func Add(root, spec string, opt Options) error {
	return AddDependency(root, spec, opt, DependencyOptions{})
}

// AddDependency edits the selected package and solves the complete workspace matrix.
func AddDependency(root, spec string, opt Options, dep DependencyOptions) error {
	return AddDependencies(root, []string{spec}, opt, dep)
}

// AddDependencies adds all requested dependencies in one workspace transaction.
func AddDependencies(root string, specs []string, opt Options, edit DependencyOptions) error {
	if opt.Locked {
		return fmt.Errorf("LOCK_INVALID: cpx add requires a writable lock file")
	}
	if len(specs) == 0 && edit.Path == "" {
		return fmt.Errorf("USAGE: cpx add requires at least one package or --path")
	}
	if len(specs) > 1 && edit.Path != "" {
		return fmt.Errorf("USAGE: --path can add only one dependency")
	}
	_, err := run(root, opt, addDependency, dependencyMutation{specs: specs, opt: edit})
	return err
}

// Remove removes a dependency from the selected package and refreshes its workspace lock.
func Remove(root, name string, opt Options, packageName string) error {
	return RemoveDependencies(root, []string{name}, opt, packageName)
}

// RemoveDependencies removes all requested dependencies in one workspace transaction.
func RemoveDependencies(root string, names []string, opt Options, pkg string) error {
	return RemoveDependenciesWithOptions(root, names, opt, DependencyOptions{Package: pkg})
}

// RemoveDependenciesWithOptions selects the regular or development dependency table.
func RemoveDependenciesWithOptions(root string, names []string, opt Options, edit DependencyOptions) error {
	if opt.Locked {
		return fmt.Errorf("LOCK_INVALID: cpx remove requires a writable lock file")
	}
	if len(names) == 0 {
		return fmt.Errorf("USAGE: cpx remove requires at least one dependency name")
	}
	_, err := run(root, opt, removeDependency, dependencyMutation{specs: names, opt: edit})
	return err
}

func run(root string, opt Options, action projectAction, mutation dependencyMutation) ([]model.Graph, error) {
	if err := opt.validateRowSelection(); err != nil {
		return nil, err
	}
	if opt.Upgrade || opt.UpgradePackage != "" {
		if action != refreshProject || opt.Locked || opt.Upgrade && opt.UpgradePackage != "" {
			return nil, fmt.Errorf("USAGE: choose either --upgrade or --upgrade-pkg with cpx build --lock-only without --frozen")
		}
		if opt.UpgradePackage != "" && !model.ValidName(opt.UpgradePackage) {
			return nil, fmt.Errorf("USAGE: invalid upgrade package name %q", opt.UpgradePackage)
		}
	}
	for attempt := 0; ; attempt++ {
		result, err := runOnce(root, opt, action, mutation)
		if !errors.Is(err, errWorkspaceChanged) || attempt >= 2 {
			return result, err
		}
	}
}

func runOnce(root string, opt Options, action projectAction, mutation dependencyMutation) ([]model.Graph, error) {
	root, err := cleanPath(".", root)
	if err != nil {
		return nil, err
	}
	store, err := openRegistry(opt)
	if err != nil {
		return nil, err
	}
	consume := action == buildProject || action == inspectProject
	readOnly := opt.Locked || action == inspectProject
	allowTemporary := consume && !opt.Locked && opt.hasRowSelection()
	release, err := lockWorkspace(root, readOnly)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := checkTransaction(root, readOnly || allowTemporary); err != nil {
		return nil, err
	}
	manifestPath := filepath.Join(root, "cpx.toml")
	lockPath := filepath.Join(root, "cpx.lock")
	beforeManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}
	beforeLock, err := readOptional(lockPath)
	if err != nil {
		return nil, err
	}
	var edit *manifestEdit
	if action == addDependency || action == removeDependency {
		edit, err = editDependency(root, beforeManifest, store, mutation, action)
		if err != nil {
			return nil, err
		}
	}
	manifest := edit.rootData(beforeManifest)
	w, err := loadWorkspace(root, manifest, edit)
	if err != nil {
		return nil, err
	}
	oldLock, lockErr := parseLock(beforeLock)
	if lockErr == nil && oldLock.ManifestSHA256 != w.hash {
		lockErr = fmt.Errorf("LOCK_STALE: cpx.lock does not match resolution inputs; run cpx build --lock-only")
	}
	jobs := w.jobs
	temporary := false
	if consume {
		jobs, temporary, err = w.active(opt, allowTemporary)
		if err != nil {
			return nil, err
		}
	} else if opt.hasRowSelection() {
		if _, _, err := w.active(opt, false); err != nil {
			return nil, err
		}
	}
	if !temporary && len(w.jobs) == 0 {
		return nil, fmt.Errorf("TARGET_UNSUPPORTED: the workspace has no applicable root target")
	}
	replay := consume && !temporary && lockErr == nil && hasSolutions(oldLock, jobs)
	useLock := opt.Locked || replay
	if useLock && lockErr != nil {
		return nil, lockErr
	}
	toResolve := w.jobs
	if useLock || action == inspectProject || temporary {
		toResolve = jobs
	}
	if edit != nil && len(edit.automatic) != 0 {
		preferred := make(map[string]bool, len(edit.automatic)+len(opt.forgetPreferences))
		maps.Copy(preferred, opt.forgetPreferences)
		for name := range edit.automatic {
			preferred[name] = true
		}
		opt.forgetPreferences = preferred
	}
	results, fresh, err := resolveJobs(w, store, toResolve, oldLock, useLock, opt)
	if err != nil {
		return nil, err
	}
	if edit != nil && len(edit.automatic) != 0 {
		if err := edit.pinSelectedVersions(w, store, results); err != nil {
			return nil, err
		}
		manifest = edit.rootData(beforeManifest)
		w, err = loadWorkspace(root, manifest, edit)
		if err != nil {
			return nil, err
		}
		results, fresh, err = resolveJobs(w, store, w.jobs, oldLock, false, opt)
		if err != nil {
			return nil, fmt.Errorf("VERSION_CONFLICT: inferred constraints failed for %s; specify explicit package constraints: %w", strings.Join(sortedKeys(edit.automatic), ", "), err)
		}
	}
	var holdPatchSource func(func() error)
	if action == buildProject {
		holdPatchSource = opt.HoldSource
	}
	patches, err := materializeResolvedPatches(w, results, fresh, holdPatchSource)
	if err != nil {
		return nil, err
	}
	var graphs []model.Graph
	if action == buildProject || action == inspectProject {
		graphs, err = makeGraphs(jobs, results, patches, action == buildProject, opt.HoldSource)
		if err != nil {
			return nil, err
		}
	}
	if useLock {
		if err := store.RegisterWorkspaceReferences(root, oldLock.references(), nil); err != nil {
			return nil, fmt.Errorf("CACHE_FAILED: register workspace lock: %w", err)
		}
	} else {
		if !readOnly && !temporary {
			body, err := marshalLock(fresh)
			if err != nil {
				return nil, err
			}
			register := func() error {
				if err := store.RegisterWorkspaceReferences(root, oldLock.references(), fresh.references()); err != nil {
					return fmt.Errorf("CACHE_FAILED: register workspace lock: %w", err)
				}
				return nil
			}
			if err := unchanged(root, beforeManifest, beforeLock); err != nil {
				return nil, err
			}
			if err := edit.checkUnchanged(root); err != nil {
				return nil, err
			}
			if err := confirmWorkspaceInputs(w, manifest, edit); err != nil {
				return nil, err
			}
			if action == buildProject && opt.DeferLockWrite != nil {
				opt.DeferLockWrite(deferredBuildLock(w, manifest, beforeLock, body, register))
			} else if err := register(); err != nil {
				return nil, err
			} else if edit != nil {
				if err := commitBoth(root, edit, beforeLock, body); err != nil {
					return nil, err
				}
			} else if !bytes.Equal(beforeLock, body) {
				if err := atomicWrite(lockPath, body); err != nil {
					return nil, err
				}
			}
		} else if oldLock != nil {
			if err := store.RegisterWorkspaceReferences(root, oldLock.references(), nil); err != nil {
				return nil, fmt.Errorf("CACHE_FAILED: register workspace lock: %w", err)
			}
		}
	}
	if action == refreshProject || edit != nil {
		return nil, nil
	}
	if readOnly || temporary || replay && len(w.manifest.Patches) != 0 {
		if err := unchanged(root, beforeManifest, beforeLock); err != nil {
			return nil, err
		}
		if err := confirmWorkspaceInputs(w, manifest, edit); err != nil {
			return nil, err
		}
		if err := checkTransaction(root, true); err != nil {
			return nil, err
		}
	}
	return graphs, nil
}

func confirmWorkspaceInputs(w *workspace, manifest []byte, edit *manifestEdit) error {
	if len(w.locals) > 1 {
		current, err := loadWorkspace(w.root, manifest, edit)
		if err != nil || current.hash != w.hash {
			return errWorkspaceChanged
		}
	}
	return confirmWorkspacePatchFiles(w)
}

func openRegistry(opt Options) (*registry.Store, error) {
	cache := opt.CacheDir
	if cache == "" {
		if supplied := os.Getenv("CPX_CACHE_DIR"); supplied != "" {
			cache = supplied
		} else {
			root, err := os.UserCacheDir()
			if err != nil {
				return nil, err
			}
			cache = filepath.Join(root, "cpx")
		}
	}
	return registry.Open(cache, opt.RegistryDir)
}

func hasSolutions(old *lockFile, jobs []job) bool {
	for _, j := range jobs {
		if old.matching(j) == nil {
			return false
		}
	}
	return true
}

func resolveJobs(w *workspace, store *registry.Store, jobs []job, old *lockFile, locked bool, opt Options) ([]resolved, *lockFile, error) {
	var results []resolved
	next := &lockFile{Format: lockFormat, ManifestSHA256: w.hash}
	snapshots := make(map[string]*registry.Snapshot)
	recipes := make(map[string]*registry.Recipe)
	packages := make(map[string]packageLock)
	registries := make(map[string]registryLock)
	upgradedPackageFound := false
	for _, j := range jobs {
		s := &solver{workspace: w, store: store, job: j, snapshots: snapshots, recipes: recipes, previous: old, upgradePackage: opt.UpgradePackage}
		previous := old.matching(j)
		if locked {
			if previous == nil {
				return nil, nil, fmt.Errorf("LOCK_SOLUTION_MISSING: %s host=%s target=%s features=%v conditions=%v; run cpx build --lock-only", j.domain, j.row.Host, j.row.Target, j.row.RootFeatures, j.row.Conditions)
			}
			s.pinned = old
		}
		if !opt.Upgrade {
			s.preferred = previous.preferences()
			for key := range s.preferred {
				if key.name == opt.UpgradePackage || opt.forgetPreferences[key.name] {
					delete(s.preferred, key)
				}
			}
		}
		nodes, state, err := s.solve()
		if err != nil {
			return nil, nil, err
		}
		solution := lockedSolution(j, nodes, state)
		if locked && !solution.equal(*previous) {
			return nil, nil, fmt.Errorf("LOCK_INVALID: %s host=%s target=%s dependency edges, features or components differ from verified metadata", j.domain, j.row.Host, j.row.Target)
		}
		for _, c := range nodes {
			if c.snapshot == nil {
				continue
			}
			upgradedPackageFound = upgradedPackageFound || c.versionRecord.Name == opt.UpgradePackage
			record := fromChoice(c, w.manifest.Patches[patchPackage(c)])
			if locked {
				prior := old.pkg(c.id)
				if prior == nil || !prior.matches(c.versionRecord) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s has no package record matching the verified registry snapshot", c.id)
				}
				if !slices.Equal(prior.SourceFiles, record.SourceFiles) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s source-files differ from verified recipe %s", c.id, record.PortTreeSHA256)
				}
				if !slices.Equal(prior.PatchSHA256, record.PatchSHA256) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s patch hashes differ from the verified recipe %s and workspace patch declarations", c.id, record.PortTreeSHA256)
				}
				if prior.OverlaySHA256 != record.OverlaySHA256 {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s overlay hash differs from the verified recipe %s", c.id, record.PortTreeSHA256)
				}
				record.EffectiveSourceTreeSHA256 = prior.EffectiveSourceTreeSHA256
			}
			packages[c.id] = record
			registries[c.snapshot.Name] = registryLock{Name: c.snapshot.Name, SHA256: c.snapshot.SHA256}
		}
		next.Solutions = append(next.Solutions, solution)
		results = append(results, resolved{j, nodes, state})
	}
	if opt.UpgradePackage != "" && !upgradedPackageFound {
		return nil, nil, fmt.Errorf("USAGE: workspace resolutions have no registry dependency named %q", opt.UpgradePackage)
	}
	for _, key := range sortedKeys(registries) {
		next.Registries = append(next.Registries, registries[key])
	}
	for _, key := range sortedKeys(packages) {
		next.Packages = append(next.Packages, packages[key])
	}
	return results, next, nil
}

func makeGraphs(jobs []job, resolvedJobs []resolved, patches map[string]appliedPatch, materialize bool, holdSource func(func() error)) ([]model.Graph, error) {
	byDigest := make(map[string]*graphSource)
	var sources []*graphSource
	var graphs []model.Graph
	for _, result := range resolvedJobs {
		j := result.job
		if !slices.ContainsFunc(jobs, func(active job) bool {
			return active.domain == j.domain && selector(active) == selector(j)
		}) {
			continue
		}
		graph := model.Graph{
			Root: j.root.id, TargetName: j.target.Name,
			Host: j.row.Host, Target: j.row.Target, Conditions: j.row.Conditions,
			Nodes: make(map[string]*model.Node),
		}
		for _, key := range orderedPackages(result.nodes) {
			c := result.nodes[key]
			dir, sourceTreeSHA256 := "", ""
			var source *graphSource
			patch := patches[c.id]
			if c.local != nil {
				dir = c.local.dir
			} else if patch.info != nil {
				sourceTreeSHA256 = patch.info.EffectiveTreeSHA256
				if materialize {
					dir = patch.dir
				}
			} else if materialize {
				digest := c.versionRecord.ArchiveSHA256 + "/" + c.versionRecord.PortTreeSHA256
				source = byDigest[digest]
				if source == nil {
					source = &graphSource{choice: c, job: j, path: result.state.paths[key]}
					byDigest[digest] = source
					sources = append(sources, source)
				}
				sourceTreeSHA256 = c.versionRecord.SourceTreeSHA256
			}
			id := c.nodeID(key)
			node := &model.Node{ID: id, Dir: dir, Manifest: c.manifest,
				Features: result.state.features[key], SourceTreeSHA256: sourceTreeSHA256, SourcePatches: patch.info,
				SourceTreeImmutable: materialize && sourceTreeSHA256 != "" && (runtime.GOOS != "windows" || holdSource != nil)}
			if source != nil {
				source.nodes = append(source.nodes, node)
			}
			for _, edge := range result.state.edges[key] {
				node.Deps = append(node.Deps, model.Edge{
					ID: result.nodes[edge.child].nodeID(edge.child), Name: edge.alias,
					Context: edge.child.context, Public: edge.public, Dev: edge.dev, Features: edge.features, Components: edge.components,
					Request: edge.original, Override: edge.override,
				})
			}
			graph.Nodes[id] = node
		}
		graphs = append(graphs, graph)
	}
	if err := materializeGraphSources(sources, holdSource); err != nil {
		return nil, err
	}
	slices.SortFunc(graphs, func(a, b model.Graph) int {
		if order := strings.Compare(a.Root, b.Root); order != 0 {
			return order
		}
		return strings.Compare(a.TargetName, b.TargetName)
	})
	return graphs, nil
}

type graphSource struct {
	choice  *choice
	job     job
	path    string
	nodes   []*model.Node
	dir     string
	release func() error
	err     error
}

func materializeGraphSources(sources []*graphSource, holdSource func(func() error)) error {
	verify := func(source *graphSource) {
		var hold func(func() error)
		if holdSource != nil {
			hold = func(release func() error) { source.release = release }
		}
		c := source.choice
		source.dir, source.err = c.snapshot.MaterializeResolved(c.recipe, hold)
	}
	workers := min(4, runtime.GOMAXPROCS(0), len(sources))
	if workers <= 1 {
		for _, source := range sources {
			verify(source)
		}
	} else {
		queue := make(chan *graphSource, len(sources))
		for _, source := range sources {
			queue <- source
		}
		close(queue)
		var group sync.WaitGroup
		for range workers {
			group.Go(func() {
				for source := range queue {
					verify(source)
				}
			})
		}
		group.Wait()
	}
	for _, source := range sources {
		if source.err != nil {
			for _, opened := range sources {
				if opened.release != nil {
					_ = opened.release()
				}
			}
			j := source.job
			return fmt.Errorf("%s (host=%s target=%s): %s: %w", j.domain, j.row.Host, j.row.Target, source.path, source.err)
		}
	}
	for _, source := range sources {
		if source.release != nil {
			holdSource(source.release)
		}
		for _, node := range source.nodes {
			node.Dir = source.dir
		}
	}
	return nil
}
