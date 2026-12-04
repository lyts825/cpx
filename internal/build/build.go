// Package build plans and executes native cpx targets with the selected private toolchain.
package build

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/toolchain"
)

type Options struct {
	Root, Target, Profile, CacheDir string
	Tools                           *toolchain.Tools
	SyncOnly, DependenciesOnly      bool
	Export                          bool
	Jobs                            int
	Progress                        func(Event)
}

// Event reports the result of one completed build action.
type Event struct {
	Completed, Total int
	Kind, Name       string
	Hit              bool
}

type Product struct {
	Name, Kind, Path           string
	RuntimeFiles, LicenseFiles []string
	install                    *exportView
}

type compileCommand struct {
	Directory string   `json:"directory"`
	File      string   `json:"file"`
	Output    string   `json:"output"`
	Arguments []string `json:"arguments"`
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
	if opt.Export && (opt.SyncOnly || opt.DependenciesOnly || len(graphs) == 0) {
		return nil, nil, fmt.Errorf("export requires a build graph with a library")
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
	if len(graphs) == 0 && !opt.SyncOnly {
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
	closeBuild := func() error {
		if install != nil {
			install.close()
		}
		var err error
		if viewRelease != nil {
			err = viewRelease()
		}
		return errors.Join(err, workspaceRelease())
	}
	defer func() {
		resultErr = errors.Join(resultErr, cacheRelease())
		if resultErr != nil {
			resultErr = errors.Join(resultErr, closeBuild())
			release = nil
		}
	}()
	if len(graphs) == 0 {
		return nil, closeBuild, writeCompileDatabase(opt.Root, nil)
	}
	state := filepath.Join(opt.Root, ".cpx")
	work := filepath.Join(state, "work")
	var workspaceProfiles map[string]model.Profile
	workspace, err := model.LoadManifest(opt.Root)
	if err == nil {
		workspaceProfiles = workspace.Profiles
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	plans := make([]*plan, 0, len(graphs))
	for _, graph := range graphs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if graph.Target != "" && graph.Target != opt.Target {
			return nil, nil, fmt.Errorf("build graph for %s cannot be built with %s", graph.Target, opt.Target)
		}
		root := graph.Nodes[graph.Root]
		if root == nil || root.Manifest == nil {
			return nil, nil, fmt.Errorf("missing build root %q", graph.Root)
		}
		if graph.Host == "" {
			graph.Host = toolchain.HostTarget()
		}
		profiles := root.Manifest.Profiles
		if _, ok := workspaceProfiles[opt.Profile]; ok {
			profiles = workspaceProfiles
		}
		profile, err := model.EffectiveProfile(opt.Profile, profiles)
		if err != nil {
			return nil, nil, err
		}
		p, err := planGraph(graph, opt.Target, profile, opt.DependenciesOnly)
		if err != nil {
			return nil, nil, err
		}
		if err := selectRuntime(opt.Tools, p); err != nil {
			return nil, nil, err
		}
		if err := configureFrameworks(opt.Tools, p); err != nil {
			return nil, nil, err
		}
		plans = append(plans, p)
	}
	var installation *exportSnapshot
	if opt.Export {
		installation, err = prepareExport(ctx, plans, opt)
		if err != nil {
			return nil, nil, err
		}
	}
	if opt.SyncOnly {
		if err := syncGeneratedHeaders(ctx, opt, work, plans); err != nil {
			return nil, nil, err
		}
		commands := []compileCommand{}
		seen := make(map[string]bool)
		for _, p := range plans {
			for _, u := range p.units {
				for _, source := range u.sources {
					tool, flags := compileFlags(opt, p, u, source, true)
					key := strings.Join(append([]string{u.dir, source, tool}, flags...), "\x00")
					if seen[key] {
						continue
					}
					seen[key] = true
					object := filepath.Join(work, "ide-objects", stem(p.root), stem(u), u.objectName(source))
					args := append([]string{tool}, flags...)
					args = append(args, "-c", "-o", object, source)
					commands = append(commands, compileCommand{Directory: u.dir, File: source, Output: object, Arguments: args})
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		return nil, closeBuild, writeCompileDatabase(opt.Root, commands)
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
	b := executor{opt: opt, stage: scratch.path, env: env, snapshot: actioncache.NewSearchSnapshot(),
		scratch: scratch, cache: cache, outputs: new(sync.Map)}
	outputs, allHits, err := b.executePlans(ctx, plans, stagedProducts)
	if err != nil {
		return nil, nil, err
	}
	if installation != nil {
		outputs, err = installation.finish(ctx, stagedProducts, plans, outputs)
		if err != nil {
			return nil, nil, err
		}
	}
	for _, p := range plans {
		if !opt.DependenciesOnly {
			product := Product{Name: p.root.name, Kind: p.root.kind, Path: p.root.output, LicenseFiles: p.licenseFiles}
			if p.runtimeFile != "" {
				product.RuntimeFiles = append(product.RuntimeFiles, p.runtimeFile)
			}
			for _, u := range p.units {
				if u != p.root && u.kind == "sharedlib" {
					product.RuntimeFiles = append(product.RuntimeFiles, u.output)
				}
			}
			products = append(products, product)
		}
	}
	var view string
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
		view, viewRelease, err = publish(ctx, stagedProducts, state, opt.Target, opt.Profile, generation, files, scratch.close)
		if err != nil {
			return nil, nil, err
		}
	}
	if installation != nil {
		install = &exportView{root: view, snapshot: installation, verified: files}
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

func stem(u *unit) string {
	return u.name + "-" + digest(u.key)[:12]
}

func storageStem(u *unit) string {
	return digest(u.key)[:16]
}

func digest(input string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
}

func writeCompileDatabase(root string, commands []compileCommand) error {
	dir := filepath.Join(root, ".cpx", "ide")
	if err := makeBuildDirectory(dir); err != nil {
		return err
	}
	slices.SortStableFunc(commands, func(a, b compileCommand) int { return strings.Compare(a.File, b.File) })
	if commands == nil {
		commands = []compileCommand{}
	}
	return platform.AtomicWrite(filepath.Join(dir, "compile_commands.json"), 0o644, func(out io.Writer) error {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(commands)
	})
}
