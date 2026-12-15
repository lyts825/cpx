package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/build"
	"cpx/internal/env"
	"cpx/internal/envshim"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/resolve"
	"cpx/internal/toolchain"
)

type inputReport struct {
	root        string
	Command     string            `json:"command"`
	Lock        string            `json:"lock_sha256"`
	Solutions   int               `json:"solutions"`
	Targets     []string          `json:"targets"`
	Packages    []string          `json:"packages"`
	Toolchain   string            `json:"toolchain,omitempty"`
	Toolchains  map[string]string `json:"toolchains,omitempty"`
	Deferred    []string          `json:"deferred_toolchains,omitempty"`
	Environment string            `json:"environment,omitempty"`
	Fallbacks   []string          `json:"source_fallbacks,omitempty"`
}

// Use the registered selection when checking an existing environment. An
// unmaterialized project can also be checked before the first compilation.
func checkEnvironment(ctx context.Context, dest string, o options, out io.Writer) (resultErr error) {
	root, member, projectErr := projectContext(o.values["project"])
	o.values["offline"] = "true"
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	opt.WorkspacePackage = member
	if _, err := os.Lstat(filepath.Join(dest, envshim.MetadataFile)); err == nil {
		read, err := envshim.ReadLease(dest)
		if err != nil {
			return err
		}
		defer releaseAfter(&resultErr, read)
		info, err := env.Inspect(dest, toolchain.BundleDigest())
		if err != nil {
			return err
		}
		if info.Stale {
			return fmt.Errorf("ENV_STALE: %s 的锁或环境配置已变化，请运行 cpx env repair", dest)
		}
		if err := envshim.RequireCurrent(dest, info.Metadata); err != nil {
			return err
		}
		if info.ToolchainStatus == "缺失" {
			return fmt.Errorf("ENV_TOOLCHAIN_MISSING: %s", info.Toolchain.Digest)
		}
		if err := env.Verify(ctx, dest, info.Metadata); err != nil {
			return err
		}
		if info.Kind == "project" {
			project := filepath.Clean(filepath.Join(dest, filepath.FromSlash(info.ProjectRoot)))
			current, currentErr := os.Stat(root)
			recorded, recordedErr := os.Stat(project)
			if o.values["env"] == "" && (projectErr != nil || currentErr != nil || recordedErr != nil || !os.SameFile(current, recorded)) {
				return fmt.Errorf("ENV_MISMATCH: %s does not belong to this project", dest)
			}
			root = project
		} else {
			root = filepath.Join(dest, ".cpx-state")
			state, err := env.StateFiles(root)
			if err != nil {
				return fmt.Errorf("ENV_CORRUPT: %w", err)
			}
			for name, expected := range state {
				data, err := os.ReadFile(filepath.Join(dest, name))
				if err != nil || !bytes.Equal(data, expected) {
					return fmt.Errorf("ENV_STALE: %s differs from %s", name, root)
				}
			}
		}
		if o.values["cache-dir"] == "" {
			opt.CacheDir = info.CacheDir()
		}
		opt.RegistryDir = cmp.Or(opt.RegistryDir, info.RegistryDir)
		opt.Target, opt.Profile, opt.Prebuilt = info.Target, info.Profile, info.Prebuilt
		opt.WorkspacePackage = info.Member
		opt.AllFeatures, opt.NoDefaultFeatures, opt.Conditions = info.AllFeatures, info.NoDefaultFeatures, info.Conditions
		opt.Features = nil
		if len(info.Features) > 0 || info.FeaturesSelected {
			opt.Features = info.Features
		}
		if !info.Dev {
			opt.SelectTarget = func(_, _, kind string) bool { return kind != "test" }
		}
		o.values["env"] = dest
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if o.values["env"] != "" || projectErr != nil {
		return fmt.Errorf("ENV_NOT_FOUND: %s", dest)
	}

	ctx, release, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, release)
	opt.Context = ctx
	return checkInputs(ctx, root, "check", opt, o, out)
}

func checkInputs(ctx context.Context, root, mode string, opt resolve.Options, o options, out io.Writer) (resultErr error) {
	var report resolve.ResolutionReport
	opt.Report = &report
	var sources []func() error
	opt.HoldSource = func(f func() error) { sources = append(sources, f) }
	defer func() {
		for _, release := range slices.Backward(sources) {
			releaseAfter(&resultErr, release)
		}
	}()
	check := mode == "check"
	all := o.values["all-targets"] != ""
	inputs := inputReport{root: root, Command: "fetch"}
	var tools *toolchain.Tools
	var graphs []model.Graph
	for {
		var err error
		graphs, err = resolve.Fetch(root, opt, all)
		if err != nil {
			return withHint(err, "核对锁和离线源，或在联网环境运行 cpx fetch --locked")
		}
		if !check {
			if err = inputs.prepareTools(ctx, opt, graphs, all); err != nil {
				return err
			}
			break
		}
		if tools == nil {
			if err := toolchain.RequirePin(root, opt.CacheDir, opt.Target, nil); err != nil {
				return err
			}
			tools, err = toolchain.OpenContext(ctx, opt.CacheDir, opt.Target, true)
			if err != nil {
				return inputToolError(err)
			}
			defer releaseAfter(&resultErr, tools.Close)
			if err := toolchain.RequirePin(root, opt.CacheDir, opt.Target, tools); err != nil {
				return err
			}
			inputs.Command, inputs.Toolchain, inputs.Environment = "env check", tools.ID, o.values["env"]
			if inputs.Environment != "" {
				m, err := envshim.LoadMetadata(inputs.Environment)
				if err != nil {
					return err
				}
				if m.Toolchain.Digest != tools.ID || m.LockSHA256 != report.LockSHA256 {
					return fmt.Errorf("ENV_STALE: %s does not match the selected compiler or lock", inputs.Environment)
				}
			}
		}
		cfg := build.Options{Root: root, Tools: tools, CacheDir: opt.CacheDir, Target: opt.Target, Profile: opt.Profile, AllowNativeTools: o.values["allow-native-tools"] != ""}
		err = build.CheckInputs(ctx, graphs, cfg)
		if err == nil {
			break
		}
		var mismatch *model.PrebuiltMismatch
		if cmp.Or(opt.Prebuilt, "auto") != "auto" || !errors.As(err, &mismatch) {
			return err
		}
		id := sourceFallbackNode(graphs, mismatch.Component)
		if id == "" || opt.SourceFallbacks[id] {
			return err
		}
		if opt.SourceFallbacks == nil {
			opt.SourceFallbacks = make(map[string]bool)
		}
		opt.SourceFallbacks[id] = true
		inputs.Fallbacks = append(inputs.Fallbacks, id)
	}
	targets, packages := map[string]bool{}, map[string]bool{}
	for _, graph := range graphs {
		targets[graph.Host+" -> "+graph.Target] = true
		for id := range graph.Nodes {
			if id != graph.Root {
				packages[id] = true
			}
		}
	}
	inputs.Lock, inputs.Solutions = report.LockSHA256, len(graphs)
	inputs.Targets, inputs.Packages = slices.Sorted(maps.Keys(targets)), slices.Sorted(maps.Keys(packages))
	if inputs.Packages == nil {
		inputs.Packages = []string{}
	}
	if o.values["json"] != "" {
		return writeJSON(out, inputs)
	}
	if o.values["quiet"] == "" {
		for _, row := range inputs.Deferred {
			if _, err := fmt.Fprintf(out, "工具链待在对应宿主核验  %s\n", row); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(out, "%s 已核验 %d 个解、%d 个依赖，锁文件未改写\n", inputs.Command, len(graphs), len(packages))
		return err
	}
	return nil
}

func inputToolError(err error) error {
	if errors.Is(err, toolchain.ErrUntrusted) {
		return phase("ARTIFACT_UNTRUSTED", err)
	}
	return phase("TOOLCHAIN_MISSING", err)
}

// Cross-host fetch prepares dependency objects for every selected row.
// Verify locally distributable compilers once per target. A vendor SDK
// is checked on an explicit selection, not required to assemble a mirror.
func (r *inputReport) prepareTools(ctx context.Context, opt resolve.Options, graphs []model.Graph, all bool) error {
	local, deferred := map[string]bool{}, map[string]bool{}
	host := model.HostTarget()
	for _, graph := range graphs {
		if graph.Host != host || !canBuildHere(graph.Target) || graph.Target == model.MSVCTarget && all {
			deferred[graph.Host+" -> "+graph.Target] = true
			continue
		}
		local[graph.Target] = true
		for id := range graph.Nodes {
			if strings.HasPrefix(id, "host:") {
				local[host] = true
				break
			}
		}
	}
	r.Toolchains = make(map[string]string)
	for _, target := range slices.Sorted(maps.Keys(local)) {
		if target == host && toolchain.BundleDigest() == "" {
			// A source-only CLI can fetch a mirror without a release SDK.
			deferred[host+" -> "+target] = true
			continue
		}
		var tools *toolchain.Tools
		var err error
		if err := toolchain.RequirePin(r.root, opt.CacheDir, target, nil); err != nil {
			return err
		}
		download := opt.Report != nil && opt.Report.FetchAllowed && !opt.Offline && !opt.Frozen
		tools, err = toolchain.OpenFrom(ctx, opt.CacheDir, target, true, toolchain.Source{Fetch: download}, nil)
		if err != nil {
			return inputToolError(err)
		}
		r.Toolchains[target] = tools.ID
		if err = errors.Join(toolchain.RequirePin(r.root, opt.CacheDir, target, tools), tools.Close()); err != nil {
			return err
		}
	}
	r.Toolchain = r.Toolchains[opt.Target]
	r.Deferred = slices.Sorted(maps.Keys(deferred))
	return nil
}
