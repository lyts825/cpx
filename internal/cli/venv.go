package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"cpx/internal/build"
	"cpx/internal/env"
	"cpx/internal/envshim"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/resolve"
	"cpx/internal/toolchain"
	"cpx/internal/version"
)

var openToolchainForEnv = toolchain.OpenContextWithProgress

func defaultEnv(root string) string { return filepath.Join(root, ".cpx", "env") }

func locateEnv(o *options) (string, error) {
	if name := o.values["env"]; name != "" {
		return filepath.Abs(name)
	}
	root, _, err := projectContext(o.values["project"])
	if err == nil {
		if err := o.selectEnvironment(root); err != nil {
			return "", err
		}
		return o.selectedEnv(root), nil
	}
	if o.values["project"] != "" || o.values["env-name"] != "" || !errors.Is(err, errNoProject) {
		return "", err
	}
	if active := os.Getenv("CPX_ENV"); active != "" {
		return filepath.Abs(active)
	}
	return "", fmt.Errorf("ENV_NOT_FOUND: 当前目录未选择环境")
}

func environmentOptions(ctx context.Context, o options) (resolve.Options, error) {
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return resolve.Options{}, err
	}
	opt, err := o.resolveOptions(ctx, cache)
	if err != nil {
		return resolve.Options{}, err
	}
	opt.Target = cmp.Or(opt.Target, toolchain.HostTarget())
	opt.Profile = cmp.Or(opt.Profile, "debug")
	return opt, nil
}

func venvCommand(ctx context.Context, o options, executable string, out, errOut io.Writer) error {
	if len(o.positional) > 1 {
		return usageError("venv 只接受一个环境目录")
	}
	root, member, err := projectContext(o.values["project"])
	kind, destination := "project", ""
	switch {
	case err == nil:
		if o.selection == nil {
			if err := o.selectEnvironment(root); err != nil {
				return err
			}
		}
		member, err = envMember(root, cmp.Or(o.values["workspace-package"], member))
		if err != nil {
			return err
		}
		destination = o.selectedEnv(root)
	case o.values["project"] != "" || !errors.Is(err, errNoProject):
		return err
	case len(o.positional) == 0:
		return usageError("在工程外运行 venv 时需要指定目录")
	default:
		kind = "standalone"
	}
	if len(o.positional) != 0 {
		destination, err = filepath.Abs(o.positional[0])
		if err != nil {
			return err
		}
	}
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	m, err := newEnvMetadata(kind, root, destination, member, opt, o)
	if err != nil {
		return err
	}
	if err := createEnvironment(ctx, destination, root, m, opt, o, executable, errOut, nil); err != nil {
		return err
	}
	return writeEnvResult(ctx, destination, o, out, errOut)
}

func envMember(root, selected string) (string, error) {
	manifest, err := model.LoadManifest(root)
	if err != nil {
		return "", phase("MANIFEST_INVALID", err)
	}
	if selected != "" || len(manifest.Workspace.Members) == 0 {
		return selected, nil
	}
	if manifest.Package.Name != "" {
		return manifest.Package.Name, nil
	}
	if len(manifest.Workspace.Members) == 1 {
		m, err := model.LoadManifest(filepath.Join(root, filepath.FromSlash(manifest.Workspace.Members[0])))
		if err != nil {
			return "", phase("MANIFEST_INVALID", err)
		}
		return m.Package.Name, nil
	}
	return "", usageError("请进入工作区成员目录，或使用 --workspace-package 选择一个成员")
}

func canBuildHere(target string) bool {
	host := toolchain.HostTarget()
	return target == host || model.IsWASI(target) || toolchain.SupportsCross(target) || (target == model.MSVCTarget && host == model.WindowsTarget)
}

func newEnvMetadata(kind, root, destination, member string, opt resolve.Options, o options) (envshim.Metadata, error) {
	if !model.SupportedTarget(opt.Target) {
		return envshim.Metadata{}, fmt.Errorf("TARGET_UNSUPPORTED: %s", opt.Target)
	}
	if !canBuildHere(opt.Target) {
		return envshim.Metadata{}, fmt.Errorf("TARGET_RESOURCE_MISSING: 当前发行文件只提供 %s 工具链", toolchain.HostTarget())
	}
	if !model.ValidName(opt.Profile) {
		return envshim.Metadata{}, usageError("无效的环境配置 %q", opt.Profile)
	}
	name := filepath.Base(destination)
	project := ""
	if kind == "project" {
		relative, err := filepath.Rel(destination, root)
		if err != nil {
			return envshim.Metadata{}, usageError("工程环境必须与工程根处于同一文件卷")
		}
		project, name = filepath.ToSlash(relative), cmp.Or(member, filepath.Base(root))
	}
	prompt := cmp.Or(o.values["prompt"], name+"/"+opt.Profile)
	if strings.ContainsAny(prompt, "\r\n\x00\"") {
		return envshim.Metadata{}, usageError("--prompt 含不适用于激活脚本的字符")
	}
	m := envshim.Metadata{Format: 1, Kind: kind, Version: version.String(), ProjectRoot: project,
		AutoPrompt: o.values["prompt"] == "", FeaturesSelected: opt.Features != nil,
		Member: member, Target: opt.Target, Profile: opt.Profile, Prebuilt: opt.Prebuilt, Features: cloneFeatures(opt.Features),
		AllFeatures: opt.AllFeatures, NoDefaultFeatures: opt.NoDefaultFeatures, Conditions: opt.Conditions,
		Dev: o.values["no-dev"] == "", IncludeSelf: o.values["include-self"] != "",
		Isolation: cmp.Or(o.values["isolation"], "strict"), Layout: cmp.Or(o.values["layout"], "flat"),
		Prompt: prompt, RegistryDir: opt.RegistryDir}
	o.selection.record(&m)
	return m, nil
}

func cloneFeatures(features []string) []string { return append([]string{}, features...) }

func validateEnvDestination(path, project, cache string, m envshim.Metadata) error {
	if filepath.Dir(path) == path || m.Kind != "ephemeral" && inside(cache, path) ||
		inside(path, cache) || project != "" && (inside(path, project) || inside(filepath.Join(project, ".git"), path)) {
		return usageError("环境目录 %q 与工程根、Git 或共享缓存重叠", path)
	}
	if m.Kind == "project" && inside(filepath.Join(project, ".cpx"), path) && path != projectEnv(project, m.Environment) &&
		path != filepath.Join(compilerWorkDir(project, m.Target, m.Profile, m.Member), "env") {
		return usageError("请使用工程的 .cpx/env、venv --name 或在 .cpx 外指定环境目录")
	}
	return nil
}

func inside(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && filepath.IsLocal(rel)
}

type envEdit func(root string, opt resolve.Options) error

func createEnvironment(ctx context.Context, dest, root string, m envshim.Metadata, opt resolve.Options, o options,
	executable string, errOut io.Writer, edit envEdit) (resultErr error) {
	if err := validateEnvDestination(dest, root, opt.CacheDir, m); err != nil {
		return err
	}
	ctx, release, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, release)
	opt.Context, opt.Progress = ctx, o.downloadProgress(errOut)
	tx, err := env.Begin(dest)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, tx.Close)
	if err := tx.Check(m, o.values["clear"] != ""); err != nil {
		return err
	}
	if m.Kind != "project" {
		pkg := "cpx-env"
		if m.Kind == "ephemeral" {
			pkg = "cpx-exec"
		}
		root, err = tx.PrepareState(m.Target, pkg)
		if err != nil {
			return err
		}
	}
	if edit != nil {
		if err := edit(root, opt); err != nil {
			return err
		}
		if o.values["no-sync-env"] != "" || opt.Locked || opt.Frozen {
			if opt.Locked || opt.Frozen {
				return nil
			}
			return tx.SyncState(root)
		}
		opt.Report = nil
	}
	return materializeEnvFromWorkspace(ctx, tx, root, m, opt, o, executable, errOut)
}

func materializeEnvFromWorkspace(ctx context.Context, tx env.Transaction, root string, m envshim.Metadata,
	opt resolve.Options, o options, executable string, errOut io.Writer) (resultErr error) {
	opt.Target, opt.Profile, opt.WorkspacePackage = m.Target, m.Profile, m.Member
	m.Prebuilt = cmp.Or(opt.Prebuilt, m.Prebuilt)
	opt.Prebuilt = m.Prebuilt
	opt.Features, opt.AllFeatures, opt.NoDefaultFeatures, opt.Conditions = m.Features, m.AllFeatures, m.NoDefaultFeatures, m.Conditions
	// Metadata stores omitted features as []. The resolver uses nil to allow
	// the workspace's sole declared row even when it enables extra features.
	if len(opt.Features) == 0 && !m.FeaturesSelected {
		opt.Features = nil
	}
	if !m.Dev {
		opt.SelectTarget = func(_, _, kind string) bool { return kind != "test" }
	}
	var releaseSources []func() error
	opt.HoldSource = func(release func() error) { releaseSources = append(releaseSources, release) }
	defer func() {
		for _, release := range slices.Backward(releaseSources) {
			releaseAfter(&resultErr, release)
		}
	}()
	var commit resolve.BuildCommit
	var report resolve.ResolutionReport
	opt.Report = &report
	opt.GuardActivation = m.Kind == "project"
	opt.DeferLockWrite = func(fn resolve.BuildCommit) { commit = fn }
	if m.Kind == "project" {
		digest, err := envshim.WorkspaceDigest(root, m.Profile)
		if err != nil {
			return phase("MANIFEST_INVALID", err)
		}
		m.WorkspaceSHA256 = digest
	}
	graphs, err := resolve.Project(root, opt)
	if err != nil {
		recordCompatibility(root, opt.Target, opt.Profile, "rejected", err)
		return err
	}
	tools := o.checkedCompiler
	if tools == nil || tools.Target != opt.Target {
		if err := toolchain.RequirePin(root, opt.CacheDir, opt.Target, nil); err != nil {
			return err
		}
		tools, err = openToolchainForEnv(ctx, opt.CacheDir, opt.Target, o.values["verify-toolchain"] != "", o.toolchainProgress(errOut))
		if err != nil {
			if errors.Is(err, toolchain.ErrUntrusted) {
				return phase("ARTIFACT_UNTRUSTED", err)
			}
			return phase("ENV_TOOLCHAIN_MISSING", err)
		}
		defer releaseAfter(&resultErr, tools.Close)
	}
	if err := toolchain.RequirePin(root, opt.CacheDir, opt.Target, tools); err != nil {
		return err
	}
	if m.Toolchain.Flavor == tools.Flavor && m.Toolchain.Digest != "" && m.Toolchain.Digest != tools.ID && o.values["upgrade-toolchain"] == "" {
		return withHint(fmt.Errorf("ENV_TOOLCHAIN_MISSING: 已登记工具链 %s 与当前工具链 %s 不符", m.Toolchain.Digest, tools.ID),
			"恢复原工具链，或运行 cpx env repair --upgrade-toolchain")
	}
	m.RegistryDir = opt.RegistryDir
	var activate func() error
	progress, finishProgress := o.buildProgress(errOut, true)
	buildOpt := build.Options{
		Root: root, Target: opt.Target, Profile: opt.Profile, CacheDir: opt.CacheDir, Tools: tools,
		ExportExcludeRoot: !m.IncludeSelf, Jobs: o.jobs, Progress: progress,
		AllowNativeTools: o.values["allow-native-tools"] != "", DeferView: func(fn func() error) { activate = fn },
	}
	handle, closeBuild, err := buildWithSourceFallback(ctx, graphs, opt, buildOpt, o, errOut, build.BuildExportLeasedContext)
	if err != nil {
		return err
	}
	finishProgress()
	defer releaseAfter(&resultErr, closeBuild)
	publish := func(swap func() error) error {
		apply := func() error {
			if m.Kind == "project" {
				digest, err := envshim.WorkspaceDigest(root, m.Profile)
				if err != nil || digest != m.WorkspaceSHA256 {
					return fmt.Errorf("WORKSPACE_CHANGED: 工程声明已改变，已放弃环境切换")
				}
			}
			if activate != nil {
				if err := activate(); err != nil {
					return err
				}
			}
			return swap()
		}
		if commit != nil {
			return commit(apply)
		}
		return apply()
	}
	// Standalone state is private to this transaction. Read its new lock
	// before copying it alongside the public manifest as one set of slots.
	if m.Kind != "project" {
		if err := publish(func() error { return nil }); err != nil {
			return err
		}
		publish = nil
	}
	m.LockSHA256 = report.LockSHA256
	m.DirectComponents, m.CXXRuntime = handle.Interface()
	m.CRT = handle.CRT()
	if m.Target == model.MSVCTarget && m.CRT == "" {
		m.CRT = "MT"
	}
	tools = tools.DriverDefaults(m.CRT)
	m.Toolchain = env.Toolchain(opt.CacheDir, tools)
	if m.Conditions == nil {
		m.Conditions = map[string]string{}
	}
	m.DirectComponents = cloneFeatures(m.DirectComponents)
	stage, err := tx.Stage()
	if err != nil {
		return err
	}
	defer tx.DiscardStage(stage)
	if err := handle.Stage(ctx, stage); err != nil {
		return err
	}
	var state map[string][]byte
	if m.Kind != "project" {
		state, err = env.StateFiles(root)
		if err != nil {
			return err
		}
	}
	return tx.Project(ctx, stage, m, tools, executable, state, handle.Evidence(), publish)
}

func writeEnvResult(ctx context.Context, path string, o options, out, errOut io.Writer) error {
	release, err := envshim.ReadLease(path)
	if err != nil {
		return err
	}
	defer release()
	info, err := env.Inspect(path, toolchain.BundleDigest())
	if err != nil {
		return err
	}
	if o.values["verify"] != "" {
		if err := envshim.RequireCurrent(path, info.Metadata); err != nil {
			return err
		}
		if err := env.Verify(ctx, path, info.Metadata); err != nil {
			return err
		}
	}
	if o.values["json"] != "" {
		return writeJSON(out, info)
	}
	if o.showProgress() {
		fmt.Fprintf(errOut, "已同步 %d 个库组件（%s / %s），可运行 cpx shell 或 cpx exec -- <命令>\n",
			info.Components, info.Target, info.Profile)
	}
	_, err = fmt.Fprintln(out, path)
	return err
}

func refreshEnvironment(ctx context.Context, dest string, m envshim.Metadata, opt resolve.Options,
	o options, executable string, errOut io.Writer) error {
	m.Version = version.String()
	root := ""
	if m.Kind == "project" {
		root = filepath.Join(dest, filepath.FromSlash(m.ProjectRoot))
		if _, err := os.Stat(filepath.Join(root, "cpx.toml")); err != nil {
			return fmt.Errorf("ENV_NOT_FOUND: 原工程已移动或不存在 %s", root)
		}
		if err := refreshDeclaration(root, &m); err != nil {
			return err
		}
	}
	opt.RegistryDir = cmp.Or(opt.RegistryDir, m.RegistryDir)
	opt.Upgrade, opt.UpgradePackage, opt.UpgradePackages = false, "", nil
	opt.Report = nil
	return createEnvironment(ctx, dest, root, m, opt, o, executable, errOut, nil)
}

func maybeAutoRefreshProjectEnv(ctx context.Context, root string, opt resolve.Options, o options, executable string, errOut io.Writer, err error) error {
	if err != nil || o.values["no-sync-env"] != "" {
		return err
	}
	dest := o.selectedEnv(root)
	m, err := envshim.LoadMetadata(dest)
	if strings.HasPrefix(fmt.Sprint(err), "ENV_NOT_FOUND:") {
		return nil
	}
	if err != nil {
		return err
	}
	if m.Kind != "project" || filepath.Clean(filepath.Join(dest, filepath.FromSlash(m.ProjectRoot))) != root {
		return fmt.Errorf("ENV_MISMATCH: %s 不是工程环境", dest)
	}
	return refreshEnvironment(ctx, dest, m, opt, o, executable, errOut)
}

func standaloneEnvDependencyCommand(ctx context.Context, dest, name string, o options, executable string, out, errOut io.Writer) error {
	if o.values["dry-run"] != "" {
		return usageError("lock --dry-run 仅支持工作区")
	}
	dest, err := filepath.Abs(dest)
	if err != nil {
		return err
	}
	m, err := envshim.LoadMetadata(dest)
	if err != nil {
		return err
	}
	if m.Kind != "standalone" {
		return usageError("只有独立环境可以通过 --env 或 CPX_ENV 修改依赖")
	}
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	opt.Target, opt.Profile, opt.RegistryDir = m.Target, m.Profile, cmp.Or(opt.RegistryDir, m.RegistryDir)
	var report resolve.ResolutionReport
	opt.Report = &report
	edit := func(root string, opt resolve.Options) error {
		edit := resolve.DependencyOptions{Package: o.values["package"], Public: o.values["public"] != "",
			Optional: o.values["optional"] != "", Features: o.features, Dev: o.values["dev"] != "", When: o.when}
		if supplied := o.values["path"]; supplied != "" {
			path, err := filepath.Abs(supplied)
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return usageError("本地依赖与环境必须在同一文件卷")
			}
			edit.Path = filepath.ToSlash(relative)
		}
		switch name {
		case "add":
			return resolve.AddDependencies(root, o.positional, opt, edit)
		case "remove":
			return resolve.RemoveDependenciesWithOptions(root, o.positional, opt, edit)
		default:
			return resolve.Refresh(root, opt)
		}
	}
	err = createEnvironment(ctx, dest, "", m, opt, o, executable, errOut, edit)
	lock := filepath.Join(dest, "cpx-env.lock")
	if name == "lock" {
		return writeLockResult(out, errOut, o, lock, report, opt.Locked || opt.Frozen, err)
	}
	return writeDependencyResult(out, errOut, o, name, lock, report, err)
}

func ephemeralEnvironment(ctx context.Context, o options, executable string, errOut io.Writer) (string, error) {
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return "", err
	}
	specs := slices.Clone(o.with)
	slices.Sort(specs)
	parts := []string{opt.Target, opt.Profile, toolchain.BundleDigest(), opt.RegistryDir}
	if policy := cmp.Or(opt.Prebuilt, "auto"); policy != "auto" {
		parts = append(parts, "--prebuilt="+policy)
	}
	key, _ := json.Marshal(append(parts, specs...))
	dest := filepath.Join(opt.CacheDir, "envs", "ephemeral-"+envshim.Digest(key)[:16])
	m, err := newEnvMetadata("ephemeral", "", dest, "", opt, o)
	if err != nil {
		return "", err
	}
	old, inspectErr := env.Inspect(dest, toolchain.BundleDigest())
	if inspectErr == nil && !old.Stale && old.ToolchainStatus == "存在" && o.values["verify-toolchain"] == "" &&
		old.Kind == m.Kind && old.Target == m.Target && old.Profile == m.Profile &&
		old.Layout == m.Layout && old.Isolation == m.Isolation && old.Dev == m.Dev &&
		cmp.Or(old.Prebuilt, "auto") == cmp.Or(m.Prebuilt, "auto") &&
		old.AllFeatures == m.AllFeatures && old.NoDefaultFeatures == m.NoDefaultFeatures &&
		slices.Equal(old.Features, m.Features) && maps.Equal(old.Conditions, m.Conditions) {
		now := time.Now()
		return dest, os.Chtimes(filepath.Join(dest, envshim.MetadataFile), now, now)
	}
	if opt.Locked || opt.Frozen {
		if inspectErr != nil {
			if strings.HasPrefix(inspectErr.Error(), "ENV_NOT_FOUND:") {
				return "", fmt.Errorf("LOCK_INVALID: exec --with 没有匹配的缓存环境，请先在不带 --locked 或 --frozen 的情况下创建")
			}
			return "", inspectErr
		}
		// The dependency list is already part of the cache key. Reproject the
		// existing state without asking add to edit a read-only lock.
		return dest, createEnvironment(ctx, dest, "", m, opt, o, executable, errOut, nil)
	}
	edit := func(root string, opt resolve.Options) error {
		return resolve.AddDependencies(root, specs, opt, resolve.DependencyOptions{})
	}
	return dest, createEnvironment(ctx, dest, "", m, opt, o, executable, errOut, edit)
}
