// Package build plans and executes native cpx targets with the selected private toolchain.
package build

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/sbom"
	"cpx/internal/toolchain"
	"cpx/internal/wasirun"
)

type Options struct {
	LockSHA256                          string
	Root, Target, Profile, CacheDir     string
	Tools                               *toolchain.Tools
	SyncOnly, DependenciesOnly          bool
	AutoIDE                             bool
	Export, SBOM, CMakeBridge           bool
	ExportExcludeRoot, ExportAllowEmpty bool
	Jobs                                int
	Progress                            func(Event)
	AllowNativeTools                    bool
	PreparedWASI                        *wasirun.PreparedModules
	// IDEReplay holds the complete CLI command that produced the IDE database.
	IDEReplay []string
	// DeferView lets the caller finish consuming products before switching the
	// current view. Activate the generation while its read lease is still held.
	DeferView func(activate func() error)
}

// Event reports the result of one completed build action.
type Event struct {
	Completed, Total int
	Kind, Name       string
	Hit              bool
}

type Product struct {
	CRT                         string
	Name, Kind, Path            string
	Package, Directory, Profile string
	RuntimeFiles, LicenseFiles  []string
	Assets                      []BundleAsset
	SBOM                        *sbom.Inventory
	install                     *exportView
}

// BundleAsset is a runtime asset declared by a package in the linked build graph.
type BundleAsset struct {
	Directory string
	model.Asset
}

func Build(graphs []model.Graph, opt Options) ([]Product, error) {
	return BuildContext(context.Background(), graphs, opt)
}

// BuildContext plans and builds native targets with cancellation.
func BuildContext(ctx context.Context, graphs []model.Graph, opt Options) ([]Product, error) {
	products, release, err := BuildLeasedContext(ctx, graphs, opt)
	if release != nil {
		err = errors.Join(err, release())
	}
	return products, err
}

// BuildLeasedContext keeps returned products available until release is called.
func BuildLeasedContext(ctx context.Context, graphs []model.Graph, opt Options) (products []Product, release func() error, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if opt.Jobs < 0 {
		return nil, nil, fmt.Errorf("jobs cannot be negative")
	}
	if opt.Tools == nil {
		return nil, nil, fmt.Errorf("missing native toolchain")
	}
	opt.Tools = opt.Tools.WithCompilerDefaults()
	if opt.Export && (opt.SyncOnly || opt.DependenciesOnly && !opt.ExportExcludeRoot || len(graphs) == 0 && !opt.ExportAllowEmpty) {
		return nil, nil, fmt.Errorf("export requires a build graph with a library")
	}
	if opt.SBOM && (opt.SyncOnly || opt.DependenciesOnly || len(graphs) == 0) {
		return nil, nil, fmt.Errorf("SBOM requires a build graph with a distribution target")
	}
	if opt.Target == "" {
		opt.Target = opt.Tools.Target
	}
	if opt.Target != opt.Tools.Target || model.OSForTarget(opt.Target) == "" {
		return nil, nil, fmt.Errorf("TARGET_UNSUPPORTED: native toolchain %q does not cover %s", opt.Tools.ID, opt.Target)
	}
	for _, tool := range []string{opt.Tools.CC, opt.Tools.CXX, opt.Tools.AR} {
		if !filepath.IsAbs(tool) {
			return nil, nil, fmt.Errorf("native toolchain path is not absolute: %q", tool)
		}
	}
	var err error
	opt.Root, err = filepath.Abs(opt.Root)
	if err != nil {
		return nil, nil, err
	}
	if opt.CacheDir == "" {
		opt.CacheDir = filepath.Join(opt.Root, ".cpx", "cache")
	}
	opt.CacheDir, err = filepath.Abs(opt.CacheDir)
	if err != nil {
		return nil, nil, err
	}
	if opt.Profile == "" {
		opt.Profile = "debug"
	}
	if filepath.Base(opt.Profile) != opt.Profile || !packageRelative(opt.Profile) || opt.Profile == "." {
		return nil, nil, fmt.Errorf("invalid profile %q", opt.Profile)
	}
	if len(graphs) == 0 && !opt.SyncOnly && !opt.ExportAllowEmpty {
		return nil, nil, nil
	}
	if err := os.MkdirAll(opt.Root, 0o755); err != nil {
		return nil, nil, err
	}
	ctx, cacheRelease, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return nil, nil, err
	}
	workspaceRelease, err := workspaceLease(ctx, opt.Root, platform.SharedLease)
	if err != nil {
		return nil, nil, errors.Join(err, cacheRelease())
	}
	var viewRelease func() error
	var install *exportView
	var generated *generatedInputs
	closeBuild := func() error {
		if install != nil {
			install.close()
		}
		var err error
		if viewRelease != nil {
			err = viewRelease()
		}
		return errors.Join(err, generated.close(), workspaceRelease())
	}
	defer func() {
		resultErr = errors.Join(resultErr, cacheRelease())
		if resultErr != nil {
			resultErr = errors.Join(resultErr, closeBuild())
			release = nil
		}
	}()
	ctx, closeNativeTools := ownNativeGeneratorTools(ctx)
	defer func() { resultErr = errors.Join(resultErr, closeNativeTools()) }()
	state := filepath.Join(opt.Root, ".cpx")
	work := filepath.Join(state, "work")
	if len(graphs) == 0 && opt.SyncOnly {
		return nil, closeBuild, syncIDE(ctx, opt, work, nil, nil)
	}
	plans, err := preparePlans(ctx, graphs, opt)
	if err != nil {
		return nil, nil, err
	}
	var installation *exportSnapshot
	var trace *exportTrace
	if opt.Export {
		installation, err = prepareExport(ctx, plans, opt)
		if err != nil {
			return nil, nil, err
		}
		trace = &installation.trace
	}
	generated, err = prepareGeneratedInputs(ctx, opt, work, plans, trace)
	if err != nil {
		return nil, nil, err
	}
	moduleBuild := moduleBuildCandidate(plans)
	if opt.Tools.CL() || opt.Tools.HostGNU() {
		moduleBuild = false
	}
	if opt.SyncOnly && !moduleBuild {
		return nil, closeBuild, syncIDE(ctx, opt, work, plans, generated)
	}
	scratch := newNativeStage(work)
	defer func() { resultErr = errors.Join(resultErr, scratch.close()) }()
	stagedProducts := filepath.Join(scratch.path, "p")
	cache, err := actioncache.OpenSession(ctx, opt.CacheDir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, cache.Close()) }()
	env, err := cleanEnvironment(opt)
	if err != nil {
		return nil, nil, err
	}
	b := executor{opt: opt, stage: scratch.path, env: env, snapshot: actioncache.SearchSnapshotFor(ctx),
		scratch: scratch, cache: cache, outputs: new(sync.Map)}
	if installation != nil {
		b.export = &installation.trace
	}
	moduleHits := true
	if moduleBuild {
		moduleHits, err = b.prepareModules(ctx, plans)
		if err != nil {
			return nil, nil, err
		}
		b.modulesPrepared = true
	}
	if opt.SyncOnly {
		if err := verifyModuleInputs(plans); err != nil {
			return nil, nil, err
		}
		return nil, closeBuild, syncIDE(ctx, opt, work, plans, generated)
	}
	buildPlans := plans
	if opt.DependenciesOnly && opt.AutoIDE {
		// Keep the full graph for the IDE, but omit root compile and link
		// actions from the dependency build.
		buildPlans = make([]*plan, len(plans))
		for i, p := range plans {
			dependencies := *p
			dependencies.units = slices.DeleteFunc(slices.Clone(p.units), func(u *unit) bool {
				return u == p.root
			})
			buildPlans[i] = &dependencies
		}
	}
	outputs, allHits, err := b.executePlans(ctx, buildPlans, stagedProducts)
	if err != nil {
		return nil, nil, err
	}
	allHits = allHits && moduleHits
	if err := verifyModuleInputs(plans); err != nil {
		return nil, nil, err
	}
	for _, plan := range plans {
		for _, unit := range plan.units {
			if unit.prebuilt != nil {
				if err := unit.prebuilt.verifyIncludes(ctx); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	if err := generated.verify(ctx); err != nil {
		return nil, nil, err
	}
	if installation != nil {
		outputs, err = installation.finish(ctx, stagedProducts, plans, outputs)
		if err != nil {
			return nil, nil, err
		}
		if opt.SBOM {
			installation.inventory = inventoryForBuild(opt, graphs, plans)
		}
	}
	for i, p := range plans {
		if !opt.DependenciesOnly {
			product := Product{CRT: p.profile.CRT, Name: p.root.name, Kind: p.root.kind, Path: p.root.output, LicenseFiles: p.licenseFiles,
				Package: p.root.pkg, Directory: p.root.dir, Profile: opt.Profile}
			if opt.SBOM && !opt.Export {
				product.SBOM = inventoryForBuild(opt, graphs[i:i+1], plans[i:i+1])
			}
			if p.runtimeFile != "" {
				product.RuntimeFiles = append(product.RuntimeFiles, p.runtimeFile)
			}
			for _, u := range p.units {
				for _, asset := range u.assets {
					product.Assets = append(product.Assets, BundleAsset{Directory: u.dir, Asset: asset})
				}
				if u != p.root && u.kind == "sharedlib" {
					product.RuntimeFiles = append(product.RuntimeFiles, u.output)
				}
				product.RuntimeFiles = append(product.RuntimeFiles, u.runtimeFiles...)
			}
			product.RuntimeFiles = unique(product.RuntimeFiles)
			products = append(products, product)
		}
	}
	var view string
	if model.IsWASI(opt.Target) && !opt.DependenciesOnly && !opt.Export {
		outputs, err = stageApplications(ctx, stagedProducts, outputs, plans, opt)
		if err != nil {
			return nil, nil, err
		}
	}
	var activateView func() error
	files := make([]productFile, len(outputs))
	for i, output := range outputs {
		files[i] = output.productFile
	}
	generation := viewDigest(files)
	if allHits {
		view, viewRelease, err = reuseCurrentView(ctx, state, opt.Target, opt.Profile, generation, files)
		if err != nil {
			return nil, nil, err
		}
	}
	if view == "" {
		if err := scratch.prepare(); err != nil {
			return nil, nil, err
		}
		if err := stageProducts(ctx, stagedProducts, outputs); err != nil {
			return nil, nil, err
		}
		finishStage := func() error { return errors.Join(generated.verify(ctx), scratch.close()) }
		var deferView func(func() error)
		if opt.DeferView != nil || opt.AutoIDE {
			deferView = func(activate func() error) { activateView = activate }
		}
		view, viewRelease, err = publish(ctx, stagedProducts, state, opt.Target, opt.Profile, generation, files, finishStage, deferView)
		if err != nil {
			return nil, nil, err
		}
	}
	if opt.AutoIDE && !opt.SyncOnly {
		if err := syncIDEAnd(ctx, opt, work, plans, generated, activateView); err != nil {
			return nil, nil, err
		}
	} else if opt.DeferView != nil && activateView != nil {
		opt.DeferView(activateView)
	}
	if installation != nil {
		install = &exportView{root: view, snapshot: installation, verified: files}
		if len(products) == 0 {
			products = append(products, Product{})
		}
	}
	for i := range products {
		p := &products[i]
		p.install = install
		if p.Path != "" {
			p.Path = filepath.Join(view, strings.TrimPrefix(p.Path, stagedProducts+string(filepath.Separator)))
		}
		for j, file := range p.RuntimeFiles {
			p.RuntimeFiles[j] = filepath.Join(view, strings.TrimPrefix(file, stagedProducts+string(filepath.Separator)))
		}
	}
	return products, closeBuild, nil
}

// CheckInputs validates the build graph and binary requirements without
// invoking generators, compilers or linkers, or publishing build views.
func CheckInputs(ctx context.Context, graphs []model.Graph, opt Options) error {
	if opt.Tools == nil || opt.Target != opt.Tools.Target {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: no toolchain for %s", opt.Target)
	}
	opt.Tools = opt.Tools.WithCompilerDefaults()
	plans, err := preparePlans(ctx, graphs, opt)
	if err != nil {
		return err
	}
	for _, p := range plans {
		for _, u := range p.units {
			if _, _, err := systemLibraries(opt.Tools, u.systemLibraries); err != nil {
				return err
			}
			for _, gen := range u.generators {
				if gen.Kind == "tool" && !opt.AllowNativeTools {
					return fmt.Errorf("CONFIG_INVALID: %s requires --allow-native-tools", u.key)
				}
			}
		}
	}
	return nil
}

func preparePlans(ctx context.Context, graphs []model.Graph, opt Options) ([]*plan, error) {
	var workspaceProfiles map[string]model.Profile
	workspace, err := model.LoadManifest(opt.Root)
	if err == nil {
		workspaceProfiles = workspace.Profiles
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	plans := make([]*plan, 0, len(graphs))
	for _, graph := range graphs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if graph.Target != "" && graph.Target != opt.Target {
			return nil, fmt.Errorf("build graph for %s cannot be built with %s", graph.Target, opt.Target)
		}
		root := graph.Nodes[graph.Root]
		if root == nil || root.Manifest == nil {
			return nil, fmt.Errorf("missing build root %q", graph.Root)
		}
		if graph.Host == "" {
			graph.Host = toolchain.HostTarget()
		}
		profile, err := model.EffectiveWorkspaceProfile(opt.Profile, workspaceProfiles, root.Manifest.Profiles)
		if err != nil {
			return nil, err
		}
		dependenciesOnly := opt.DependenciesOnly && !opt.AutoIDE
		if opt.ExportAllowEmpty && !dependenciesOnly {
			// Environments may export their own library targets. The external
			// build still owns root executables and tests.
			dependenciesOnly = !slices.ContainsFunc(root.Manifest.Targets, func(target model.Target) bool {
				return target.Name == graph.TargetName && library(target.Kind)
			})
		}
		p, err := planGraph(graph, opt.Target, profile, dependenciesOnly)
		if err != nil {
			return nil, err
		}
		if err := selectRuntime(opt.Tools, p); err != nil {
			return nil, err
		}
		if err := validatePrebuiltPlan(ctx, opt.Tools, p); err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	return plans, nil
}

func stem(u *unit) string {
	return u.name + "-" + digest(u.key)[:12]
}

func storageStem(u *unit) string {
	return digest(u.key)[:16]
}

func digest(input string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
}
