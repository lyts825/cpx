package resolve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/registry"
)

// BuildCommit publishes the new resolution and activates its build view under
// the same workspace write lease. A nil activation publishes only the lock.
type BuildCommit func(activate func() error) error

type Options struct {
	Context     context.Context
	Target      string
	RegistryDir string
	CacheDir    string
	Profile     string
	Prebuilt    string
	// LocalMSVC permits an unpinned local VS build of an otherwise native
	// Windows project. Such a row is transient and never enters a shared lock.
	LocalMSVC         bool
	CrossCompile      bool
	SourceFallbacks   map[string]bool
	Locked            bool
	Frozen            bool
	Offline           bool
	Fetch             bool
	Progress          func(registry.FetchProgress)
	Features          []string
	AllFeatures       bool
	NoDefaultFeatures bool
	Conditions        map[string]string
	WorkspacePackage  string
	// SelectTarget limits the build graphs and their materialized inputs.
	// Creating a lock still resolves the complete workspace matrix.
	SelectTarget    func(pkg, name, kind string) bool
	Upgrade         bool
	UpgradePackage  string
	UpgradePackages []string
	Report          *ResolutionReport
	HoldSource      func(release func() error)
	// DeferLockWrite lets native commands publish a newly solved lock after their
	// work succeeds. The commit rechecks the workspace under its write lease.
	DeferLockWrite func(commit BuildCommit)
	// GuardActivation also rechecks an unchanged or temporary resolution
	// immediately before an external environment becomes visible.
	GuardActivation   bool
	forgetPreferences map[string]bool
	allLockedTargets  bool
	previewLock       bool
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
	metadataProject
	refreshProject
	addDependency
	removeDependency
)

// Project resolves the active host/target graphs and prepares verified sources.
func Project(root string, opt Options) ([]model.Graph, error) {
	return run(root, opt, buildProject, dependencyMutation{})
}

// Fetch verifies the same inputs that building would use, without modifying
// project files, invoking the compiler, or publishing an environment.
func Fetch(root string, opt Options, all bool) ([]model.Graph, error) {
	if all && (opt.Target != "" || opt.hasRowSelection() || opt.WorkspacePackage != "" || opt.SelectTarget != nil) {
		return nil, fmt.Errorf("USAGE: --all-targets cannot be combined with a target, feature, condition or member selector")
	}
	opt.allLockedTargets = all
	opt.Locked = !opt.Frozen
	return Project(root, opt)
}

// Inspect resolves the active graphs without changing the project manifest or
// lock file. It prepares sources in online mode or when explicitly fetching.
func Inspect(root string, opt Options) ([]model.Graph, error) {
	return run(root, opt, inspectProject, dependencyMutation{})
}

// Metadata inspects the active graphs with the configured prebuilt selection policy.
func Metadata(root string, opt Options) ([]model.Graph, error) {
	return run(root, opt, metadataProject, dependencyMutation{})
}

// Refresh updates all declared solutions and prepares missing online objects.
func Refresh(root string, opt Options) error {
	_, err := run(root, opt, refreshProject, dependencyMutation{})
	return err
}

// PreviewLock resolves the same matrix as Refresh without publishing a lock,
// recovering a pending workspace transaction, or replacing cache references.
func PreviewLock(root string, opt Options) error {
	opt.previewLock = true
	return Refresh(root, opt)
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
	if opt.Locked || opt.Frozen {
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
	if opt.Locked || opt.Frozen {
		return fmt.Errorf("LOCK_INVALID: cpx remove requires a writable lock file")
	}
	if len(names) == 0 {
		return fmt.Errorf("USAGE: cpx remove requires at least one dependency name")
	}
	_, err := run(root, opt, removeDependency, dependencyMutation{specs: names, opt: edit})
	return err
}

func run(root string, opt Options, action projectAction, mutation dependencyMutation) ([]model.Graph, error) {
	if opt.Context != nil {
		if err := opt.Context.Err(); err != nil {
			return nil, err
		}
	}
	if err := opt.validateRowSelection(); err != nil {
		return nil, err
	}
	if opt.Locked && opt.Frozen {
		return nil, fmt.Errorf("USAGE: --locked and --frozen cannot be combined")
	}
	if opt.Frozen && opt.Fetch {
		return nil, fmt.Errorf("USAGE: --frozen and --fetch cannot be combined; use --locked --fetch to retrieve pinned objects")
	}
	if opt.Offline && opt.Fetch {
		return nil, fmt.Errorf("USAGE: --offline and --fetch cannot be combined")
	}
	upgrades := upgradeTargets(opt)
	if opt.Upgrade || len(upgrades) != 0 {
		if action != refreshProject || opt.Locked || opt.Frozen || opt.Upgrade && len(upgrades) != 0 {
			return nil, fmt.Errorf("USAGE: choose either --upgrade or --upgrade-package with cpx lock without --locked or --frozen")
		}
		for _, pkg := range upgrades {
			if !model.ValidName(pkg) {
				return nil, fmt.Errorf("USAGE: invalid upgrade package name %q", pkg)
			}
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
	started := time.Now()
	root, err := cleanPath(".", root)
	if err != nil {
		return nil, err
	}
	pinned := opt.Locked || opt.Frozen
	inspect := action == inspectProject || action == metadataProject
	consume := action == buildProject || inspect
	readOnly := pinned || inspect || opt.previewLock || mutation.migration != nil && mutation.migration.apply == ""
	allowTemporary := consume && !pinned && opt.hasRowSelection()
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
	rootManifest, err := model.ParseManifest(beforeManifest)
	if err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: %s: %w", manifestPath, err)
	}
	store, err := openRegistry(opt, rootManifest)
	if err != nil {
		return nil, err
	}
	var edit *manifestEdit
	if m := mutation.migration; m != nil {
		edit, err = m.edits(root, beforeManifest, beforeLock)
		if err != nil {
			return nil, err
		}
	} else if action == addDependency || action == removeDependency {
		edit, err = editDependency(root, beforeManifest, rootManifest.Overrides, store, mutation, action)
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
	if lockErr == nil && oldLock.ManifestSHA256 != w.hash && !opt.Frozen {
		lockErr = fmt.Errorf("LOCK_STALE: cpx.lock does not match resolution inputs; run cpx lock")
	}
	jobs := w.jobs
	temporary := false
	if opt.allLockedTargets {
		if lockErr != nil {
			return nil, lockErr
		}
		jobs, err = offlineJobs(w, oldLock)
		if err != nil {
			return nil, err
		}
	} else if consume {
		jobs, temporary, err = w.active(opt, allowTemporary)
		if err != nil {
			return nil, err
		}
		if action == buildProject && opt.SelectTarget != nil {
			jobs = slices.DeleteFunc(jobs, func(j job) bool {
				return !opt.SelectTarget(j.root.manifest.Package.Name, j.target.Name, j.target.Kind)
			})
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
	useLock := pinned || replay
	if useLock && lockErr != nil {
		return nil, lockErr
	}
	toResolve := w.jobs
	if useLock || inspect || temporary {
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
	prepareSources := action == buildProject || mutation.migration != nil || store.OnlineEnabled() && !opt.Offline || opt.Fetch
	if pinned && !prepareSources {
		prepareSources = slices.ContainsFunc(fresh.Registries, func(pin registryLock) bool { return pin.Kind == registry.SparseKind }) ||
			slices.ContainsFunc(fresh.Packages, func(pin packageLock) bool { return pin.Kind == directKind })
	}
	activeResults := results
	if consume {
		activeResults = activeResolutions(results, jobs)
	}
	if prepareSources || pinned || action == metadataProject {
		selectNative := action == buildProject || action == metadataProject
		if err := w.preparePrebuilt(activeResults, holdPatchSource, fresh, useLock && oldLock != nil, patches, opt, selectNative); err != nil {
			return nil, err
		}
	}
	sources, err := prepareGraphSources(activeResults, patches, prepareSources, holdPatchSource)
	if err != nil {
		return nil, err
	}
	if consume {
		graphs = makeGraphs(activeResults, patches, sources, prepareSources, holdPatchSource != nil, fresh, useLock)
	}
	if m := mutation.migration; m != nil {
		body, err := marshalLock(fresh)
		if err != nil {
			return nil, err
		}
		if err := m.review(edit, beforeLock, body, oldLock, fresh); err != nil {
			return nil, err
		}
		if m.apply == "" {
			if err := unchanged(root, beforeManifest, beforeLock); err != nil {
				return nil, err
			}
			if err := edit.checkUnchanged(root); err != nil {
				return nil, err
			}
			return nil, confirmWorkspaceInputs(w, manifest, edit)
		}
	}
	lockChanged := false
	lockSnapshot := beforeLock
	if opt.previewLock {
		body, err := marshalLock(fresh)
		if err != nil {
			return nil, err
		}
		if err := unchanged(root, beforeManifest, beforeLock); err != nil {
			return nil, err
		}
		if err := confirmWorkspaceInputs(w, manifest, edit); err != nil {
			return nil, err
		}
		lockChanged = !bytes.Equal(beforeLock, body)
	} else if useLock {
		if err := store.RegisterWorkspaceReferences(root, oldLock.references(), nil); err != nil {
			return nil, fmt.Errorf("CACHE_FAILED: register workspace lock: %w", err)
		}
	} else {
		if !readOnly && !temporary {
			body, err := marshalLock(fresh)
			if err != nil {
				return nil, err
			}
			lockChanged = !bytes.Equal(beforeLock, body)
			lockSnapshot = body
			register := func() error {
				if err := confirmDirectPorts(results); err != nil {
					return err
				}
				if err := store.RegisterWorkspaceReferences(root, oldLock.references(), fresh.references()); err != nil {
					return fmt.Errorf("CACHE_FAILED: register workspace lock: %w", err)
				}
				return nil
			}
			deferWrite := action == buildProject && opt.DeferLockWrite != nil
			if !deferWrite {
				if err := register(); err != nil {
					return nil, err
				}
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
			if deferWrite {
				opt.DeferLockWrite(deferredBuildLock(w, manifest, beforeLock, body, register))
			} else if edit != nil {
				if err := commitBoth(root, edit, beforeLock, body); err != nil {
					return nil, err
				}
			} else if lockChanged {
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
	if opt.GuardActivation && action == buildProject && opt.DeferLockWrite != nil && (useLock || readOnly || temporary) {
		opt.DeferLockWrite(deferredBuildLock(w, manifest, beforeLock, beforeLock, func() error { return confirmDirectPorts(results) }))
	}
	if opt.Report != nil {
		reportLock := fresh
		if useLock && oldLock != nil {
			reportLock = oldLock
		}
		*opt.Report = buildResolutionReport(oldLock, reportLock, lockChanged, useLock, time.Since(started))
		opt.Report.FetchAllowed = store.FetchAllowed()
		if lockSnapshot != nil {
			opt.Report.LockSHA256 = fmt.Sprintf("%x", sha256.Sum256(lockSnapshot))
		}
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
	if action == refreshProject || edit != nil {
		return nil, nil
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

func registryCacheDir(opt Options) (string, error) {
	cache := opt.CacheDir
	if cache == "" {
		if supplied := os.Getenv("CPX_CACHE_DIR"); supplied != "" {
			cache = supplied
		} else {
			return platform.DefaultCacheDir()
		}
	}
	return cache, nil
}

func openRegistry(opt Options, manifest *model.Manifest) (*registry.Store, error) {
	cache, err := registryCacheDir(opt)
	if err != nil {
		return nil, err
	}
	ctx := opt.Context
	if ctx == nil {
		ctx = context.Background()
	}
	policy := registry.FetchPolicy{
		Refresh: !opt.Offline && !opt.Locked && !opt.Frozen,
		Fetch:   !opt.Offline && !opt.Frozen,
	}
	// Pinned signature proofs are checked with the local trust configuration
	// even when neither metadata refresh nor object fetching is allowed.
	config, err := registry.LoadConfig(manifest)
	if err != nil {
		return nil, err
	}
	return registry.OpenWithConfig(ctx, cache, opt.RegistryDir, config, policy, opt.Progress)
}

func upgradeTargets(opt Options) []string {
	var targets []string
	if opt.UpgradePackage != "" {
		targets = append(targets, opt.UpgradePackage)
	}
	for _, name := range opt.UpgradePackages {
		if name != "" && !slices.Contains(targets, name) {
			targets = append(targets, name)
		}
	}
	return targets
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
	w.sdkHold = opt.HoldSource
	var results []resolved
	next := &lockFile{Format: lockFormat, ManifestSHA256: w.hash}
	snapshots := make(map[string]*registry.Snapshot)
	recipes := make(map[string]*registry.Recipe)
	directs := make(map[string]*registry.DirectPackage)
	packages := make(map[string]packageLock)
	registries := make(map[string]registryLock)
	upgradeSet := make(map[string]bool)
	for _, name := range upgradeTargets(opt) {
		upgradeSet[name] = true
	}
	upgradedFound := make(map[string]bool, len(upgradeSet))
	for _, j := range jobs {
		s := &solver{workspace: w, store: store, job: j, snapshots: snapshots, recipes: recipes, directs: directs, previous: old, upgradePackages: upgradeSet}
		previous := old.matching(j)
		if locked {
			if previous == nil {
				return nil, nil, fmt.Errorf("LOCK_SOLUTION_MISSING: %s host=%s target=%s features=%v conditions=%v; run cpx lock", j.domain, j.row.Host, j.row.Target, j.row.RootFeatures, j.row.Conditions)
			}
			s.pinned = old
		}
		if !opt.Upgrade {
			s.preferred = previous.preferences()
			for key := range s.preferred {
				if upgradeSet[key.name] || opt.forgetPreferences[key.name] {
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
		for key, c := range nodes {
			if c.direct != nil {
				packages[c.id] = fromDirectChoice(c)
				continue
			}
			if c.snapshot == nil {
				continue
			}
			if upgradeSet[c.versionRecord.Name] {
				upgradedFound[c.versionRecord.Name] = true
			}
			workspacePatches := w.manifest.Patches[patchPackage(c)]
			if c.manifest.Build.Driver == "prebuilt" && len(workspacePatches) != 0 {
				return nil, nil, fmt.Errorf("PATCH_UNSUPPORTED: prebuilt SDK %s cannot be changed by a workspace source patch", c.id)
			}
			record := fromChoice(c, workspacePatches)
			record.Artifacts = packages[c.id].Artifacts
			if c.manifest.Build.Driver == "native" && len(c.manifest.Artifacts) != 0 {
				record.Artifacts = make([]registry.ArtifactReference, 0, len(c.manifest.Artifacts))
				for i := range c.manifest.Artifacts {
					record.Artifacts = append(record.Artifacts, registry.ArtifactPin(&c.manifest.Artifacts[i]))
				}
				slices.SortFunc(record.Artifacts, func(a, b registry.ArtifactReference) int { return strings.Compare(a.Variant, b.Variant) })
			}
			if variant := state.artifacts[key]; variant != nil {
				pin := registry.ArtifactPin(variant)
				if !slices.Contains(record.Artifacts, pin) {
					record.Artifacts = append(record.Artifacts, pin)
				}
				if locked && (old.pkg(c.id) == nil || !slices.Contains(old.pkg(c.id).Artifacts, pin)) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s prebuilt variant differs from its locked object digests", c.id)
				}
			}
			if locked {
				prior := old.pkg(c.id)
				if prior == nil || !prior.matches(c.versionRecord) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s has no package record matching the verified registry snapshot", c.id)
				}
				if c.manifest.Build.Driver == "native" && !slices.Equal(prior.Artifacts, record.Artifacts) {
					return nil, nil, fmt.Errorf("LOCK_INVALID: %s native artifact pins differ from the verified recipe", c.id)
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
			registries[c.snapshot.Name] = registryLock{
				Name: c.snapshot.Name, Kind: c.snapshot.Kind, SHA256: c.snapshot.SHA256, Signed: c.snapshot.Signed,
			}
		}
		next.Solutions = append(next.Solutions, solution)
		results = append(results, resolved{j, nodes, state})
	}
	for _, name := range upgradeTargets(opt) {
		if !upgradedFound[name] {
			return nil, nil, fmt.Errorf("USAGE: workspace resolutions have no registry dependency named %q", name)
		}
	}
	for _, key := range sortedKeys(registries) {
		next.Registries = append(next.Registries, registries[key])
	}
	for _, key := range sortedKeys(packages) {
		p := packages[key]
		slices.SortFunc(p.Artifacts, func(a, b registry.ArtifactReference) int { return strings.Compare(a.Variant, b.Variant) })
		next.Packages = append(next.Packages, p)
	}
	return results, next, nil
}

func activeResolutions(results []resolved, jobs []job) []resolved {
	type jobKey struct{ domain, selector string }
	selected := make(map[jobKey]bool, len(jobs))
	for _, j := range jobs {
		selected[jobKey{j.domain, selector(j)}] = true
	}
	var active []resolved
	for _, result := range results {
		if j := result.job; selected[jobKey{j.domain, selector(j)}] {
			active = append(active, result)
		}
	}
	return active
}

func prepareGraphSources(resolvedJobs []resolved, patches map[string]appliedPatch, prepare bool, holdSource func(func() error)) (map[string]*graphSource, error) {
	if !prepare {
		return nil, nil
	}
	byDigest := make(map[string]*graphSource)
	var sources []*graphSource
	for _, result := range resolvedJobs {
		for _, key := range orderedPackages(result.nodes) {
			c := result.nodes[key]
			if c.snapshot == nil && c.direct == nil || patches[c.id].info != nil || c.manifest.Build.Driver == "prebuilt" || result.state.prebuilt[key] != nil {
				continue
			}
			digest := c.sourceObjectKey()
			if byDigest[digest] != nil {
				continue
			}
			source := &graphSource{choice: c, job: result.job, path: result.state.paths[key]}
			byDigest[digest] = source
			sources = append(sources, source)
		}
	}
	if err := materializeGraphSources(sources, holdSource); err != nil {
		return nil, err
	}
	return byDigest, nil
}

func makeGraphs(resolvedJobs []resolved, patches map[string]appliedPatch, sources map[string]*graphSource, materialized, held bool, closure *lockFile, existing bool) []model.Graph {
	var graphs []model.Graph
	for _, result := range resolvedJobs {
		j := result.job
		graph := model.Graph{
			Root: j.root.id, TargetName: j.target.Name,
			Host: j.row.Host, Target: j.row.Target, Conditions: j.row.Conditions,
			Nodes: make(map[string]*model.Node),
		}
		for _, key := range orderedPackages(result.nodes) {
			c := result.nodes[key]
			dir, sourceTreeSHA256 := "", ""
			prebuilt := c.prefix
			if prepared := result.state.prebuilt[key]; prepared != nil {
				prebuilt = prepared
			}
			patch := patches[c.id]
			if c.local != nil {
				dir = c.local.dir
			} else if prebuilt != nil {
				dir = prebuilt.Root
			} else if patch.info != nil {
				sourceTreeSHA256 = patch.info.EffectiveTreeSHA256
				if materialized {
					dir = patch.dir
				}
			} else if source := sources[c.sourceObjectKey()]; source != nil {
				dir = source.dir
				sourceTreeSHA256 = c.versionRecord.SourceTreeSHA256
				if c.direct != nil {
					sourceTreeSHA256 = c.direct.Pin.SourceTreeSHA256
					if effective := c.direct.Pin.PatchedTreeSHA256; effective != "" {
						sourceTreeSHA256 = effective
						patch.info = &model.SourcePatches{
							SHA256: c.manifest.Source.Patches, OverlaySHA256: c.direct.Pin.OverlaySHA256,
							OriginalTreeSHA256: c.direct.Pin.SourceTreeSHA256, EffectiveTreeSHA256: effective,
						}
					}
				}
			}
			id := c.nodeID(key)
			node := &model.Node{ID: id, Dir: dir, Manifest: c.graphManifest(),
				Features: result.state.features[key], SourceTreeSHA256: sourceTreeSHA256, SourcePatches: patch.info,
				WorkspaceMember:     c.local != nil && strings.HasPrefix(c.local.id, "workspace:"),
				Prebuilt:            prebuilt,
				NativeSourcePinned:  existing && c.snapshot != nil && c.manifest.Build.Driver == "native" && sourceArchivePinned(closure, c.id),
				SourceTreeImmutable: materialized && sourceTreeSHA256 != "" && (runtime.GOOS != "windows" || held)}
			for _, edge := range result.state.edges[key] {
				node.Deps = append(node.Deps, model.Edge{
					ID: result.nodes[edge.child].nodeID(edge.child), Name: edge.alias,
					Context: edge.child.context, Public: edge.public, Dev: edge.dev, BuildOnly: edge.buildOnly, Features: edge.features, Components: edge.components,
					Request: edge.original, Override: edge.override,
				})
			}
			graph.Nodes[id] = node
		}
		graphs = append(graphs, graph)
	}
	slices.SortFunc(graphs, func(a, b model.Graph) int {
		if order := strings.Compare(a.Root, b.Root); order != 0 {
			return order
		}
		return strings.Compare(a.TargetName, b.TargetName)
	})
	return graphs
}

type graphSource struct {
	choice  *choice
	job     job
	path    string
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
		if c.direct != nil {
			source.dir, source.err = c.direct.Materialize(hold)
		} else {
			source.dir, source.err = c.snapshot.MaterializeResolved(c.recipe, hold)
		}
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
	var failures []error
	for _, source := range sources {
		if source.err != nil {
			j := source.job
			failures = append(failures, fmt.Errorf("%s (host=%s target=%s): %s: %w", j.domain, j.row.Host, j.row.Target, source.path, source.err))
		}
	}
	if len(failures) > 0 {
		for _, opened := range sources {
			if opened.release != nil {
				failures = append(failures, opened.release())
			}
		}
		return errors.Join(failures...)
	}
	for _, source := range sources {
		if source.release != nil {
			holdSource(source.release)
		}
	}
	return nil
}
