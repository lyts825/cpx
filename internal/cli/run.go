package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"cpx/internal/actioncache"
	"cpx/internal/build"
	"cpx/internal/bundle"
	"cpx/internal/model"
	"cpx/internal/notices"
	"cpx/internal/platform"
	"cpx/internal/registry"
	"cpx/internal/resolve"
	"cpx/internal/toolchain"
	"cpx/internal/version"
)

type phaseError struct {
	code string
	err  error
}

// TargetError preserves the selected native target and requested build target
// for diagnostics after resolution.
type TargetError struct {
	Triple, Subject string
	cause           error
}

func (e *TargetError) Error() string { return e.cause.Error() }
func (e *TargetError) Unwrap() error { return e.cause }

func (e *phaseError) Error() string { return e.err.Error() }
func (e *phaseError) Unwrap() error { return e.err }

func phase(code string, err error) error {
	if err == nil {
		return nil
	}
	return &phaseError{code, err}
}

var diagnostic = regexp.MustCompile(`(?:^|[[:space:]])([A-Z][A-Z0-9_]+):`)

// Classify maps a diagnostic to the published process exit status. The inner
// package can provide a more specific cause, e.g. a bad archive during build.
func Classify(err error) (string, int) {
	if code := diagnosticCode(err); code != "" {
		return code, statusFor(code)
	}
	code := "CONFIG_INVALID"
	var e *phaseError
	if errors.As(err, &e) {
		code = e.code
	}
	return code, statusFor(code)
}

func diagnosticCode(err error) string {
	for err != nil {
		// Tool stderr and quoted source lines follow the error heading. Only
		// the heading of each cause can supply a cpx diagnostic code.
		heading, _, _ := strings.Cut(err.Error(), "\n")
		for _, fields := range diagnostic.FindAllStringSubmatch(heading, -1) {
			if statusFor(fields[1]) != 0 {
				return fields[1]
			}
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, cause := range joined.Unwrap() {
				if code := diagnosticCode(cause); code != "" {
					return code
				}
			}
			break
		}
		err = errors.Unwrap(err)
	}
	return ""
}

func statusFor(code string) int {
	switch code {
	case "OFFLINE_OBJECT_MISSING", "OFFLINE_TOOL_UNSUPPORTED", "TOOLCHAIN_MISSING", "TARGET_RESOURCE_MISSING":
		return 3
	case "ARTIFACT_UNTRUSTED", "INTEGRITY_FAILURE", "WORKSPACE_TRANSACTION_INVALID":
		return 4
	case "BUILD_FAILED", "BUNDLE_FAILED", "RUN_FAILED", "TEST_FAILED", "CACHE_FAILED",
		"MODULE_SCAN_FAILED", "MODULE_DUPLICATE", "MODULE_MISSING", "MODULE_CYCLE", "PCH_FAILED",
		"WASI_EXEC_FAILED", "WASI_FUEL_EXHAUSTED", "WASI_RESOURCE_LIMIT":
		return 5
	case "CONFIG_INVALID", "USAGE", "MANIFEST_INVALID", "LOCK_INVALID", "LOCK_STALE", "LOCK_SOLUTION_MISSING",
		"VERSION_CONFLICT", "FEATURE_CONFLICT", "DEPENDENCY_CYCLE", "SOURCE_CONFLICT", "GRAPH_INVALID",
		"TARGET_UNSUPPORTED", "MODULE_UNSUPPORTED", "WASI_MODULE_INVALID", "WASI_IMPORT_DENIED",
		"RUNTIME_ABI_CONFLICT", "RUNTIME_NAME_CONFLICT", "LINK_SEMANTICS_UNAVAILABLE",
		"PREBUILT_INCOMPATIBLE", "PREBUILT_VARIANT_MISSING", "PREBUILT_VARIANT_AMBIGUOUS",
		"WORKSPACE_BUSY", "WORKSPACE_CHANGED", "WORKSPACE_TRANSACTION_CONFLICT", "WORKSPACE_TRANSACTION_PENDING":
		return 2
	default:
		return 0
	}
}

// DiagnosticSummary supplies a consistent heading while preserving the original
// diagnostic code and compiler, operating system or resolver detail.
func DiagnosticSummary(code string) string {
	switch code {
	case "USAGE":
		return "命令参数有误"
	case "RUN_FAILED":
		return "程序运行失败"
	case "TEST_FAILED":
		return "测试失败"
	case "CACHE_FAILED":
		return "缓存操作失败"
	case "BUNDLE_FAILED":
		return "应用打包失败"
	}
	switch statusFor(code) {
	case 3:
		return "缺少离线对象或目标资源"
	case 4:
		return "完整性校验失败"
	case 5:
		return "构建失败"
	default:
		return "配置或依赖解析失败"
	}
}

func Run(args []string, out, errOut io.Writer) error {
	return RunContext(context.Background(), args, out, errOut)
}

// RunContext executes a CLI command with cancellation for native work.
func RunContext(ctx context.Context, args []string, out, errOut io.Writer) error {
	inv, err := ParseInvocation(args)
	if err != nil {
		return err
	}
	return inv.RunContext(ctx, out, errOut)
}

func (inv Invocation) RunContext(ctx context.Context, out, errOut io.Writer) (resultErr error) {
	args := inv.Args
	if len(args) == 0 {
		indexHelp(out)
		return nil
	}
	name := args[0]
	switch name {
	case "-h", "--help":
		switch len(args) {
		case 1:
			indexHelp(out)
		case 2:
			cmd, found := lookup(args[1])
			if !found {
				return usageError("未知命令 %q", args[1])
			}
			commandHelp(out, cmd)
		default:
			return usageError("%s 最多接受一个命令名", name)
		}
		return nil
	case "--version", "-V", "--licenses":
		if len(args) != 1 {
			return usageError("%s 不接受其他参数", name)
		}
		if name == "--licenses" {
			return notices.Write(out)
		}
		_, err := fmt.Fprintf(out, "cpx %s (%s)\n", version.String(), toolchain.HostTarget())
		return err
	}
	cmd, found := lookup(name)
	if !found {
		return usageError("未知命令 %q；使用 cpx --help 查看命令", name)
	}
	o, err := parse(cmd, args[1:])
	if err != nil {
		return err
	}
	if o.help {
		commandHelp(out, cmd)
		return nil
	}
	o.structured = inv.JSON
	n := len(o.positional)
	valid := n == 0
	switch name {
	case "remove":
		valid = n >= 1
	case "add":
		valid = n >= 1 || o.values["path"] != ""
		if o.values["path"] != "" && n > 1 {
			return usageError("--path 一次只能添加一个本地包")
		}
	case "new", "tree", "build", "run", "test":
		valid = n <= 1
		if n == 1 && strings.TrimSpace(o.positional[0]) == "" {
			if name == "tree" {
				return usageError("tree 需要非空包名")
			}
			return usageError("%s 需要非空位置参数", name)
		}
	}
	if !valid {
		return usageError("用法  cpx %s", cmd.usage)
	}
	var mode string
	switch name {
	case "new":
		template, err := newProjectTemplate(o)
		if err != nil {
			return err
		}
		path, create := ".", initProject
		if n == 1 {
			path, create = o.positional[0], createProject
		}
		dir, err := create(path, template)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "已创建 %s\n", dir)
		return err
	case "clean":
		return cleanCommand(ctx, o, out)
	case "tree":
		if registryMode(o) {
			return registryCommand(ctx, o, out, errOut)
		}
	case "build":
		mode, err = buildMode(o)
		if err != nil {
			return err
		}
		if mode == "pack-port" {
			return packPortCommand(ctx, o, out)
		}
	}
	workspacePackage := o.values["workspace-package"]
	workspaceWildcard := false
	if n == 1 && (name == "build" || name == "run" || name == "test" || name == "tree") {
		workspacePackage, workspaceWildcard, err = workspaceTargetScope(name, mode, o.positional[0], workspacePackage)
		if err != nil {
			return err
		}
	}
	root, err := projectRoot(o.values["project"])
	if err != nil {
		return err
	}
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	ctx, release, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	if mode == "explain" {
		target := o.values["target"]
		if target != "" && !model.SupportedTarget(target) {
			return fmt.Errorf("TARGET_UNSUPPORTED: %s", target)
		}
		s, err := actioncache.ExplainFiltered(cache, root, o.positional[0], target, o.values["profile"])
		if err == nil && o.values["json"] != "" {
			report := newBuildResult(mode, target, o.values["profile"])
			report.Message = strings.TrimSuffix(s, "\n")
			return writeJSON(out, report)
		}
		return writeResult(out, s, err)
	}
	opt := resolve.Options{
		Context: ctx, Target: o.values["target"], RegistryDir: o.values["registry-dir"], CacheDir: cache,
		Profile: o.values["profile"], Locked: o.values["frozen"] != "",
		Fetch: o.values["fetch"] != "", Progress: o.downloadProgress(errOut),
		AllFeatures:       o.values["all-features"] != "",
		NoDefaultFeatures: o.values["no-default-features"] != "", Conditions: o.conditions,
		WorkspacePackage: workspacePackage, Upgrade: o.values["upgrade"] != "",
		UpgradePackage: o.values["upgrade-pkg"],
	}
	if name != "add" {
		opt.Features = o.features
	}
	if opt.RegistryDir == "" {
		opt.RegistryDir = os.Getenv("CPX_REGISTRY_DIR")
	}
	if opt.RegistryDir != "" {
		opt.RegistryDir, err = filepath.Abs(opt.RegistryDir)
		if err != nil {
			return err
		}
	}
	if opt.Target != "" && !model.SupportedTarget(opt.Target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", opt.Target)
	}
	lock := filepath.Join(root, "cpx.lock")
	switch name {
	case "add":
		err := resolve.AddDependencies(root, o.positional, opt, resolve.DependencyOptions{
			Package: o.values["package"], Path: o.values["path"], Public: o.values["public"] != "",
			Optional: o.values["optional"] != "", Features: o.features,
			Dev: o.values["dev"] != "", Update: o.values["update"] != "",
		})
		return writeDependencyResult(out, o, name, lock, err)
	case "remove":
		err := resolve.RemoveDependenciesWithOptions(root, o.positional, opt, resolve.DependencyOptions{
			Package: o.values["package"], Dev: o.values["dev"] != "",
		})
		return writeDependencyResult(out, o, name, lock, err)
	case "tree":
		graphs, err := resolve.Inspect(root, opt)
		if err != nil {
			return err
		}
		query := ""
		if n != 0 && !workspaceWildcard {
			query = o.positional[0]
		}
		if o.values["json"] != "" {
			return printTreeJSON(out, graphs, query)
		}
		if query == "" {
			return printTree(out, graphs)
		}
		return printWhy(out, graphs, query)
	}
	switch mode {
	case "lock-only":
		return writeBuildPath(out, o, mode, lock, resolve.Refresh(root, opt))
	case "export-offline":
		path, err := resolve.ExportOffline(root, o.values["export-offline"], opt)
		return writeBuildPath(out, o, mode, path, err)
	}
	return buildCommand(ctx, name, mode, root, inv.Executable, o, opt, out, errOut)
}

func workspaceTargetScope(command, mode, selector, workspacePackage string) (string, bool, error) {
	if command == "tree" && strings.HasPrefix(strings.TrimPrefix(selector, "host:"), "path:") {
		return workspacePackage, false, nil
	}
	member, wildcard := strings.CutSuffix(selector, "/*")
	if !wildcard {
		if strings.ContainsRune(selector, '*') {
			return "", false, usageError("无效的工作区目标通配 %q，应写成 包名/*", selector)
		}
		return workspacePackage, false, nil
	}
	if !model.ValidName(member) {
		return "", false, usageError("无效的工作区包名 %q", member)
	}
	if mode == "explain" {
		return "", false, usageError("--explain 需要具体包名或目标名，不接受 %q", selector)
	}
	if workspacePackage != "" && workspacePackage != member {
		return "", false, usageError("目标通配 %q 与 --workspace-package %q 的包名不同", selector, workspacePackage)
	}
	return member, true, nil
}

func buildMode(o options) (string, error) {
	mode := ""
	for _, key := range []string{"lock-only", "deps-only", "compile-commands", "export", "export-offline", "explain", "bundle", "pack-port"} {
		if o.values[key] == "" {
			continue
		}
		if mode != "" {
			return "", usageError("--%s 和 --%s 只能选择一个", mode, key)
		}
		mode = key
	}
	if mode != "pack-port" {
		for _, key := range []string{"source", "registry-name", "artifacts-dir", "sign-key"} {
			if o.values[key] != "" {
				return "", usageError("--%s 需要 --pack-port", key)
			}
		}
	}
	var allowed []string
	if o.values["cmake"] != "" && mode != "export" {
		return "", usageError("--cmake 需要同时指定 --export")
	}
	if o.values["sbom"] != "" && mode != "bundle" && mode != "export" {
		return "", usageError("--sbom 需要同时指定 --bundle 或 --export")
	}
	if o.values["upgrade"] != "" || o.values["upgrade-pkg"] != "" {
		if mode != "lock-only" {
			return "", usageError("--upgrade 和 --upgrade-pkg 需要同时指定 --lock-only")
		}
		if o.values["frozen"] != "" || (o.values["upgrade"] != "" && o.values["upgrade-pkg"] != "") {
			return "", usageError("--upgrade、--upgrade-pkg 和 --frozen 只能选择一个")
		}
	}
	switch mode {
	case "lock-only", "export-offline":
		if len(o.positional) != 0 {
			return "", usageError("--%s 不接受位置目标", mode)
		}
		allowed = []string{mode, "project", "cache-dir", "registry-dir", "frozen", "fetch", "quiet", "json"}
		if mode == "lock-only" {
			allowed = append(allowed, "upgrade", "upgrade-pkg")
		}
	case "pack-port":
		if len(o.positional) != 0 {
			return "", usageError("--pack-port 不接受位置目标")
		}
		allowed = []string{"pack-port", "source", "registry-dir", "registry-name", "artifacts-dir", "sign-key", "quiet", "json"}
	case "explain":
		if len(o.positional) != 1 {
			return "", usageError("--explain 需要一个包或目标名")
		}
		allowed = []string{"explain", "project", "cache-dir", "release", "profile", "target", "json"}
	default:
		return mode, nil
	}
	if o.values["release"] != "" && !slices.Contains(allowed, "release") {
		return "", usageError("--%s 不接受 --release", mode)
	}
	for _, key := range slices.Sorted(maps.Keys(o.values)) {
		if !slices.Contains(allowed, key) {
			return "", usageError("--%s 不接受 --%s", mode, key)
		}
	}
	return mode, nil
}

func writeResult(out io.Writer, s string, err error) error {
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, strings.TrimSuffix(s, "\n"))
	return err
}

func releaseAfter(result *error, release func() error) {
	if err := release(); err != nil {
		*result = errors.Join(*result, phase("CACHE_FAILED", err))
	}
}

func cleanCommand(ctx context.Context, o options, out io.Writer) error {
	collect := o.values["cache"] != ""
	purge := o.values["purge-cache"] != ""
	dist := o.values["dist"] != ""
	if dist && (collect || purge) {
		return usageError("--dist 不能与 --cache 或 --purge-cache 一起使用")
	}
	if collect && purge {
		return usageError("--cache 和 --purge-cache 只能选择一个")
	}
	if collect || purge {
		if purge && (o.values["max-age"] != "" || o.values["project"] != "") {
			return usageError("--purge-cache 不接受 --max-age 或 --project")
		}
		age, err := maxAge(o.values["max-age"])
		if err != nil {
			return err
		}
		cache, err := cacheDirectory(o.values["cache-dir"])
		if err != nil {
			return err
		}
		return collectCache(ctx, cache, o, age, out)
	}
	for _, key := range []string{"dry-run", "max-age", "cache-dir"} {
		if o.values[key] != "" {
			return usageError("--%s 需要同时指定 --cache 或 --purge-cache", key)
		}
	}
	root, err := projectRoot(o.values["project"])
	if err != nil {
		return err
	}
	if dist {
		busy, err := bundle.CleanDist(ctx, root)
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		if busy {
			return fmt.Errorf("WORKSPACE_BUSY: %s 的分发目录正在使用中", root)
		}
		_, err = fmt.Fprintf(out, "已清理 %s 的应用分发目录。\n", root)
		return err
	}
	if err := build.Clean(ctx, root); err != nil {
		return phase("CACHE_FAILED", err)
	}
	_, err = fmt.Fprintf(out, "已清理 %s 的构建视图、工作目录和 IDE 输出。\n", root)
	return err
}

func collectCache(ctx context.Context, cache string, o options, age time.Duration, out io.Writer) (resultErr error) {
	dry := o.values["dry-run"] != ""
	if o.values["purge-cache"] != "" {
		count, busy, err := platform.PurgeCache(ctx, cache, dry, registry.RemoveCacheTree)
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		if busy {
			return fmt.Errorf("WORKSPACE_BUSY: 缓存 %s 正在使用中，等待活动命令退出后可重新清空", cache)
		}
		action := "已清理"
		if dry {
			action = "预计清理"
		}
		_, err = fmt.Fprintf(out, "%s %s 中的 %d 个顶层缓存项。\n", action, cache, count)
		return err
	}
	start := o.values["project"]
	root, err := projectRoot(start)
	if err != nil && (start != "" || !errors.Is(err, errNoProject)) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return phase("CACHE_FAILED", err)
	}
	ctx, release, acquired, err := platform.TryCollectCacheContext(ctx, cache)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	if !acquired {
		_, err := fmt.Fprintln(out, "缓存正在使用中，本次回收已跳过。")
		return err
	}
	defer releaseAfter(&resultErr, release)
	cutoff := time.Now().Add(-age)
	report, err := actioncache.GCContext(ctx, cache, root, dry, age)
	if err := writeResult(out, report, phase("CACHE_FAILED", err)); err != nil {
		return err
	}
	for _, prune := range []func(string, time.Time, bool) (string, error){registry.Prune, toolchain.Prune} {
		if err := ctx.Err(); err != nil {
			return phase("CACHE_FAILED", err)
		}
		report, err := prune(cache, cutoff, dry)
		if err := writeResult(out, report, phase("CACHE_FAILED", err)); err != nil {
			return err
		}
	}
	if root != "" {
		count, err := build.PruneViews(ctx, root, dry)
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		verb := "已回收"
		if dry {
			verb = "可回收"
		}
		_, err = fmt.Fprintf(out, "%s %d 个历史构建视图。\n", verb, count)
		return err
	}
	return nil
}

func maxAge(value string) (time.Duration, error) {
	if value == "" {
		return 30 * 24 * time.Hour, nil
	}
	multiplier := time.Duration(1)
	if days, ok := strings.CutSuffix(value, "d"); ok {
		value, multiplier = days+"h", 24
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration < 0 || duration > time.Duration(1<<63-1)/multiplier {
		return 0, usageError("--max-age 需要非负时长，例如 30d 或 24h")
	}
	return duration * multiplier, nil
}

func buildCommand(ctx context.Context, name, mode, root, executable string, o options, opt resolve.Options, out, errOut io.Writer) (resultErr error) {
	jsonOutput := o.values["json"] != ""
	var completedTestFailure bool
	if jsonOutput {
		destination := out
		var report bytes.Buffer
		out = &report
		// Publish successful JSON only after committing the lock and build view.
		// A completed test report also describes unsuccessful child executions.
		defer func() {
			if (resultErr == nil || completedTestFailure) && report.Len() != 0 {
				_, err := report.WriteTo(destination)
				resultErr = errors.Join(resultErr, err)
			}
		}()
	}
	started := time.Now()
	if err := ctx.Err(); err != nil {
		return phase("BUILD_FAILED", err)
	}
	if opt.Profile == "" {
		opt.Profile = "debug"
	}
	selected := ""
	if len(o.positional) != 0 {
		selected = o.positional[0]
	}
	_, workspaceWildcard := strings.CutSuffix(selected, "/*")
	var sourceLeases []func() error
	opt.HoldSource = func(close func() error) { sourceLeases = append(sourceLeases, close) }
	defer func() {
		for i := len(sourceLeases) - 1; i >= 0; i-- {
			releaseAfter(&resultErr, sourceLeases[i])
		}
	}()
	var commitLock resolve.BuildCommit
	opt.DeferLockWrite = func(commit resolve.BuildCommit) { commitLock = commit }
	graphs, err := resolve.Project(root, opt)
	if err != nil {
		return err
	}
	graphs = selectGraphs(graphs, name, mode, selected)
	if len(graphs) == 0 {
		if name == "test" && (selected == "" || workspaceWildcard) {
			target := opt.Target
			if target == "" {
				target = toolchain.HostTarget()
			}
			if commitLock != nil {
				if err := commitLock(nil); err != nil {
					return err
				}
			}
			_, err := runTests(ctx, productRunner{target: target}, nil, opt.Profile, started, o, out, errOut)
			completedTestFailure = err != nil
			return err
		}
		return usageError("%s 没有匹配的目标 %q", name, selected)
	}
	if len(graphs) > 1 && (name == "run" || selected != "" && !workspaceWildcard) {
		var targets []string
		for _, graph := range graphs {
			pkg := graph.Nodes[graph.Root].Manifest.Package.Name
			targets = append(targets, pkg+"/"+graph.TargetName)
		}
		slices.Sort(targets)
		return usageError("多个目标匹配（%s），请指定完整目标名，例如 cpx %s %s", strings.Join(slices.Compact(targets), "、"), name, targets[0])
	}
	target := graphs[0].Target
	defer func() {
		if resultErr != nil {
			resultErr = &TargetError{Triple: target, Subject: selected, cause: resultErr}
		}
	}()
	if target != toolchain.HostTarget() {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: 当前发行文件提供 %s 工具链，请在 %s 主机上构建", toolchain.HostTarget(), target)
	}
	if err := ctx.Err(); err != nil {
		return phase("BUILD_FAILED", err)
	}
	tools, err := toolchain.OpenContext(ctx, opt.CacheDir, target, o.values["verify-toolchain"] != "")
	if err != nil {
		if errors.Is(err, toolchain.ErrUntrusted) {
			return phase("ARTIFACT_UNTRUSTED", err)
		}
		return phase("TOOLCHAIN_MISSING", err)
	}
	defer releaseAfter(&resultErr, tools.Close)
	var activateView func() error
	products, releaseView, err := build.BuildLeasedContext(ctx, graphs, build.Options{
		DeferView: func(activate func() error) { activateView = activate },
		Root:      root, Target: target, Profile: opt.Profile, CacheDir: opt.CacheDir, Tools: tools,
		SyncOnly: mode == "compile-commands", DependenciesOnly: mode == "deps-only", Export: mode == "export", Jobs: o.jobs, Progress: o.progress(errOut),
		AllowNativeTools: o.values["allow-native-tools"] != "",
		IDEReplay:        ideReplayCommand(executable, root, target, selected, o, opt),
		SBOM:             o.values["sbom"] != "", CMakeBridge: o.values["cmake"] != "",
	})
	if err != nil {
		return phase("BUILD_FAILED", err)
	}
	if releaseView != nil {
		defer releaseAfter(&resultErr, releaseView)
	}
	defer func() {
		if resultErr != nil {
			return
		}
		if commitLock != nil {
			resultErr = commitLock(activateView)
		} else if activateView != nil {
			resultErr = phase("BUILD_FAILED", activateView())
		}
	}()
	report := newBuildResult(mode, target, opt.Profile)
	switch mode {
	case "export":
		prefix, err := filepath.Abs(o.values["export"])
		if err != nil {
			return err
		}
		installed, err := build.ExportContext(ctx, products, prefix)
		if err != nil {
			return phase("BUILD_FAILED", err)
		}
		if jsonOutput {
			report.Path = installed
			return writeJSON(out, report)
		}
		_, err = fmt.Fprintln(out, installed)
		return err
	case "deps-only":
		if jsonOutput {
			return writeJSON(out, report)
		}
		if o.values["quiet"] != "" {
			return nil
		}
		_, err := fmt.Fprintf(out, "依赖已就绪  %s  %s\n", target, opt.Profile)
		return err
	case "compile-commands":
		report.Path = filepath.Join(root, ".cpx", "ide", "compile_commands.json")
		if jsonOutput {
			return writeJSON(out, report)
		}
		_, err := fmt.Fprintln(out, report.Path)
		return err
	}
	// Bundle directories are keyed by application name. Reject ambiguous
	// workspace names before any directory can replace another's output.
	publishAll := name == "run" || name == "test" && o.values["no-run"] == "" || mode == "bundle"
	if publishAll {
		seen := make(map[string]bool)
		for _, p := range products {
			if p.Kind != "bin" && p.Kind != "test" {
				continue
			}
			key := strings.ToLower(p.Name)
			if seen[key] {
				return usageError("分发目录中存在同名目标 %s，请用 包名/目标名 选择一个", p.Name)
			}
			seen[key] = true
		}
		if mode == "bundle" && len(seen) == 0 {
			return usageError("--bundle 需要一个可执行目标")
		}
	}
	runner := productRunner{root: root, target: target, tools: tools, args: o.forward}
	if name == "test" {
		subject, err := runTests(ctx, runner, products, opt.Profile, started, o, out, errOut)
		completedTestFailure = err != nil
		if subject != "" {
			selected = subject
		}
		return err
	}
	for _, p := range products {
		selected = p.Name
		if err := ctx.Err(); err != nil {
			return phase(nativeFailureCode(name), err)
		}
		if name == "run" {
			_, _, err := runner.execute(ctx, name, p, "", os.Stdin, 0, out, errOut)
			return err
		}
		file := p.Path
		if mode == "bundle" && (p.Kind == "bin" || p.Kind == "test") {
			path, release, err := bundle.CreateLeasedContext(ctx, root, target, p, tools)
			if err != nil {
				return phase("BUNDLE_FAILED", err)
			}
			defer releaseAfter(&resultErr, release)
			file = path
		}
		if jsonOutput {
			report.Products = append(report.Products, productResult(p, file))
		} else if o.values["quiet"] == "" {
			if _, err := fmt.Fprintf(out, "%s  %s  %s\n", p.Kind, p.Name, file); err != nil {
				return err
			}
		}
	}
	if jsonOutput {
		return writeJSON(out, report)
	}
	return nil
}

func (o options) progress(w io.Writer) func(build.Event) {
	if !o.showProgress() {
		return nil
	}
	hits := 0
	return func(e build.Event) {
		if e.Hit {
			hits++
		}
		if !e.Hit || o.values["verbose"] != "" {
			suffix := ""
			if e.Hit {
				suffix = "（缓存命中）"
			}
			fmt.Fprintf(w, "[%d/%d] %s %s%s\n", e.Completed, e.Total, e.Kind, e.Name, suffix)
		}
		if e.Completed == e.Total {
			fmt.Fprintf(w, "缓存命中 %d/%d，执行 %d 个动作。\n", hits, e.Total, e.Total-hits)
		}
	}
}

func (o options) showProgress() bool {
	return !o.structured && o.values["quiet"] == "" && o.values["json"] == ""
}

func (o options) downloadProgress(w io.Writer) func(registry.FetchProgress) {
	if !o.showProgress() {
		return nil
	}
	return func(e registry.FetchProgress) {
		if e.Done {
			fmt.Fprintf(w, "已下载 %q（%d 字节）\n", e.Label, e.Downloaded)
		} else if e.Total < 0 {
			fmt.Fprintf(w, "下载 %q（%d 字节）\n", e.Label, e.Downloaded)
		} else {
			fmt.Fprintf(w, "下载 %q（%d/%d 字节）\n", e.Label, e.Downloaded, e.Total)
		}
	}
}

func nativeFailureCode(name string) string {
	switch name {
	case "run":
		return "RUN_FAILED"
	case "test":
		return "TEST_FAILED"
	default:
		return "BUILD_FAILED"
	}
}

func ideReplayCommand(executable, root, target, selected string, o options, opt resolve.Options) []string {
	if executable == "" {
		executable = "cpx"
	}
	args := []string{executable, "build"}
	if selected != "" {
		args = append(args, selected)
	}
	args = append(args, "--compile-commands", "--project", root, "--target", target, "--profile", opt.Profile, "--cache-dir", opt.CacheDir)
	if opt.Locked {
		args = append(args, "--frozen")
	}
	if opt.RegistryDir != "" {
		args = append(args, "--registry-dir", opt.RegistryDir)
	}
	if opt.WorkspacePackage != "" {
		args = append(args, "--workspace-package", opt.WorkspacePackage)
	}
	if len(opt.Features) != 0 {
		args = append(args, "--features", strings.Join(opt.Features, ","))
	}
	if opt.AllFeatures {
		args = append(args, "--all-features")
	}
	if opt.NoDefaultFeatures {
		args = append(args, "--no-default-features")
	}
	for _, name := range slices.Sorted(maps.Keys(opt.Conditions)) {
		args = append(args, "--condition", name+"="+opt.Conditions[name])
	}
	if o.values["allow-native-tools"] != "" {
		args = append(args, "--allow-native-tools")
	}
	return args
}

func selectGraphs(graphs []model.Graph, command, mode, selected string) []model.Graph {
	result := make([]model.Graph, 0, len(graphs))
	member, workspaceWildcard := strings.CutSuffix(selected, "/*")
	skipTests := command == "build" && mode != "deps-only" && mode != "compile-commands" && (selected == "" || workspaceWildcard)
	for _, graph := range graphs {
		root := graph.Nodes[graph.Root]
		if root == nil || root.Manifest == nil {
			continue
		}
		pkg := root.Manifest.Package.Name
		if workspaceWildcard && pkg != member {
			continue
		}
		for _, t := range root.Manifest.Targets {
			if t.Name != graph.TargetName || selected != "" && !workspaceWildcard && selected != t.Name && selected != pkg+"/"+t.Name {
				continue
			}
			if command == "run" && t.Kind != "bin" || command == "test" && t.Kind != "test" || skipTests && t.Kind == "test" {
				continue
			}
			result = append(result, graph)
			break
		}
	}
	return result
}
