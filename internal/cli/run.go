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
	"regexp"
	"slices"
	"strings"
	"time"

	"cpx/internal/actioncache"
	"cpx/internal/build"
	"cpx/internal/bundle"
	"cpx/internal/env"
	"cpx/internal/envshim"
	"cpx/internal/model"
	"cpx/internal/notices"
	"cpx/internal/platform"
	"cpx/internal/registry"
	"cpx/internal/resolve"
	"cpx/internal/teamcache"
	"cpx/internal/timings"
	"cpx/internal/toolchain"
	"cpx/internal/version"
	"cpx/internal/wasirun"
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
	case "OFFLINE_OBJECT_MISSING", "OFFLINE_TOOL_UNSUPPORTED", "TOOLCHAIN_MISSING", "TARGET_RESOURCE_MISSING", "COMPILER_BINDING_STALE",
		"ENV_NOT_FOUND", "ENV_TOOLCHAIN_MISSING", "CMAKE_TOOL_MISSING", "REGISTRY_UNCONFIGURED", "DOWNLOAD_FAILED", "DOWNLOAD_NOT_FOUND":
		return 3
	case "ARTIFACT_UNTRUSTED", "INTEGRITY_FAILURE", "WORKSPACE_TRANSACTION_INVALID", "ENV_CORRUPT":
		return 4
	case "BUILD_FAILED", "BUNDLE_FAILED", "RUN_FAILED", "TEST_FAILED", "CACHE_FAILED", "DAEMON_UNAVAILABLE",
		"MODULE_SCAN_FAILED", "MODULE_DUPLICATE", "MODULE_MISSING", "MODULE_CYCLE", "PCH_FAILED",
		"WASI_EXEC_FAILED", "WASI_FUEL_EXHAUSTED", "WASI_RESOURCE_LIMIT", "ENV_BUSY", "COMPILER_CHECK_FAILED", "CMAKE_CONFIGURE_FAILED":
		return 5
	case "CONFIG_INVALID", "USAGE", "MANIFEST_INVALID", "LOCK_INVALID", "LOCK_STALE", "LOCK_SOLUTION_MISSING",
		"VERSION_CONFLICT", "FEATURE_CONFLICT", "DEPENDENCY_CYCLE", "SOURCE_CONFLICT", "GRAPH_INVALID",
		"TARGET_UNSUPPORTED", "TOOLCHAIN_MISMATCH", "MODULE_UNSUPPORTED", "WASI_MODULE_INVALID", "WASI_IMPORT_DENIED", "WASI_PERMISSION_DENIED",
		"RUNTIME_ABI_CONFLICT", "RUNTIME_NAME_CONFLICT", "LINK_SEMANTICS_UNAVAILABLE",
		"PREBUILT_INCOMPATIBLE", "PREBUILT_VARIANT_MISSING", "PREBUILT_VARIANT_AMBIGUOUS",
		"WORKSPACE_BUSY", "WORKSPACE_CHANGED", "WORKSPACE_TRANSACTION_CONFLICT", "WORKSPACE_TRANSACTION_PENDING",
		"ENV_MISMATCH", "ENV_STALE", "ENV_UNOWNED", "ENV_HEADER_CONFLICT", "CMAKE_INVALID", "CMAKE_UNSUPPORTED":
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
	case "COMPILER_CHECK_FAILED":
		return "编译器自检失败"
	case "CMAKE_CONFIGURE_FAILED":
		return "CMake 配置失败"
	case "CMAKE_UNSUPPORTED":
		return "CMake 工程使用了尚未支持的特性"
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
	if inv.Color == "" {
		inv.Color = "auto"
	}
	args := inv.Args
	if len(args) == 0 {
		indexHelp(out, inv.Color, false)
		return nil
	}
	name := args[0]
	switch name {
	case "-h", "--help":
		return helpArgs(out, inv.Color, name == "--help", args[1:])
	case "--version", "-V":
		args = append([]string{"version"}, args[1:]...)
		name = "version"
	case "--licenses":
		if len(args) != 1 {
			return usageError("%s 不接受其他参数", name)
		}
		return notices.Write(out)
	}
	cmd, found := lookup(name)
	if !found {
		return withHint(usageError("未知命令 %q", name), suggestCommand(name))
	}
	switch name {
	case "help":
		return helpArgs(out, inv.Color, true, args[1:])
	case "registry":
		return registryCommand(ctx, cmd, args[1:], inv, out, errOut)
	case "cache":
		return cacheCommand(ctx, cmd, args[1:], inv, out, errOut)
	case "env":
		return envCommand(ctx, cmd, args[1:], inv, out, errOut)
	case "compiler":
		return compilerCommand(ctx, cmd, args[1:], inv, out, errOut)
	case "daemon":
		return daemonCommand(ctx, cmd, args[1:], inv, out)
	case "team":
		return teamCommand(ctx, cmd, args[1:], inv, out)
	case "generate-shell-completion":
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			commandHelp(out, cmd, inv.Color, args[1] == "--help")
			return nil
		}
		return completionCommand(args[1:], out)
	}
	o, err := parse(cmd, args[1:])
	if err != nil {
		return err
	}
	o.color = inv.Color
	o.structured = inv.JSON
	if o.help {
		commandHelp(out, cmd, inv.Color, o.helpLong)
		return nil
	}
	if o.values["publish-cache"] != "" && o.values["shared-cache"] == "" {
		return usageError("--publish-cache 需要同时指定 --shared-cache")
	}
	if o.values["publish-cache"] != "" {
		// A signing build must verify the complete installed toolchain.
		o.values["verify-toolchain"] = "true"
	}
	if o.values["shared-cache"] != "" && o.values["allow-native-tools"] != "" {
		return usageError("--shared-cache 不能与 --allow-native-tools 同用")
	}
	if request, ok := ctx.Value(daemonBuildKey{}).(daemonBuild); ok {
		if err := request.apply(&o); err != nil {
			return err
		}
	} else if o.values["daemon"] != "" {
		return daemonBuildCommand(ctx, inv, o, out, errOut)
	}
	if o.values["timings"] != "" {
		ctx = timings.Enable(ctx)
		if o.values["json"] == "" {
			defer timings.Print(ctx, errOut)
		}
	}
	if name == "search" || name == "info" {
		return indexRegistryCommand(ctx, cmd, o, out, errOut)
	}
	if name == "package" || name == "publish" {
		return projectPackageCommand(ctx, cmd, o, inv.Executable, out, errOut)
	}
	if name == "version" {
		if len(o.positional) != 0 {
			return usageError("用法  cpx %s", cmd.usage)
		}
		if o.values["json"] != "" {
			return writeJSON(out, map[string]string{
				"version": version.String(),
				"edition": version.Edition,
				"host":    toolchain.HostTarget(),
			})
		}
		_, err := fmt.Fprintf(out, "cpx %s (%s)\n", version.String(), toolchain.HostTarget())
		return err
	}
	switch name {
	case "venv":
		return venvCommand(ctx, o, inv.Executable, out, errOut)
	case "exec", "shell":
		return envExecute(ctx, name, o, inv.Executable, out, errOut)
	}
	if name == "run" && len(o.positional) > 0 && strings.EqualFold(filepath.Ext(o.positional[0]), ".wasm") && o.values["script"] == "" {
		if len(o.positional) != 1 {
			return usageError("WASI 应用参数放在 -- 后面")
		}
		for key := range o.values {
			switch key {
			case "allow-env", "allow-dir", "allow-write-dir", "allow-manage-dir", "timeout", "engine", "max-threads", "quiet", "verbose":
			default:
				return usageError("直接运行 .wasm 时不支持 --%s", key)
			}
		}
		return runWASI(ctx, o.positional[0], o, out, errOut)
	}
	if name == "run" && o.vmOptions() && (o.values["script"] != "" || o.values["cmake"] != "" || len(o.positional) > 0 && isScriptPath(o.positional[0])) {
		return usageError("执行引擎、运行权限、线程上限和运行超时仅适用于 WASI 应用")
	}
	// Handle script mode for add/remove/run before project validation.
	if (name == "add" || name == "remove") && o.values["script"] != "" {
		if name == "add" && len(o.positional) == 0 && o.values["path"] == "" {
			return usageError("用法  cpx %s", cmd.usage)
		}
		if name == "add" && o.values["path"] != "" && len(o.positional) > 1 {
			return usageError("--path 一次只能添加一个本地包")
		}
		if name == "remove" && len(o.positional) == 0 {
			return usageError("用法  cpx %s", cmd.usage)
		}
		return editScriptDependenciesCommand(name, o, out, errOut)
	}
	if name == "run" && o.values["cmake"] == "" {
		if o.values["script"] != "" {
			forwarded := append(slices.Clone(o.positional), o.forward...)
			return runScriptCommand(ctx, o.values["script"], forwarded, inv.Executable, o, out, errOut)
		}
		if len(o.positional) >= 1 && isScriptPath(o.positional[0]) {
			forwarded := append(slices.Clone(o.positional[1:]), o.forward...)
			return runScriptCommand(ctx, o.positional[0], forwarded, inv.Executable, o, out, errOut)
		}
		if len(o.with) != 0 || o.values["edition"] != "" {
			return withHint(
				usageError("--with 和 --edition 仅用于单文件 C/C++ 脚本模式"),
				"示例：`cpx run --with curated/fmt hello.cpp`",
			)
		}
	}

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
	case "explain":
		valid = n == 1 && strings.TrimSpace(o.positional[0]) != ""
	case "init", "tree", "build", "sync", "run", "test", "export":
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

	switch name {
	case "init":
		return initCommand(o, out, errOut)
	case "clean":
		return cleanProjectCommand(ctx, o, out)
	}

	// Command-specific option validation before opening workspace/cache.
	if name == "metadata" && o.values["format-version"] != "1" && o.values["format-version"] != "2" {
		return usageError("metadata 需要 --format-version 1 或 2")
	}
	if name == "build" && o.values["sbom"] != "" && o.values["bundle"] == "" {
		return usageError("--sbom 需要同时指定 --bundle（导出库物料清单请使用 cpx export -o <目录> --sbom）")
	}
	if name == "lock" {
		if err := validateLockOptions(o); err != nil {
			return err
		}
	}
	var exportOfflinePath string
	if name == "export" {
		var err error
		exportOfflinePath, err = validateExportOptions(o)
		if err != nil {
			return err
		}
		if o.values["from-cmake"] != "" {
			if o.values["compiler"] != "" {
				return usageError("--from-cmake 不接受 --compiler")
			}
			return exportFromCMake(ctx, o, inv.Executable, out, errOut)
		}
	}
	workspacePackage := o.values["workspace-package"]
	workspaceWildcard := false
	if n == 1 && (name == "build" || name == "sync" || name == "run" || name == "test" || name == "tree" || name == "export") {
		workspacePackage, workspaceWildcard, err = workspaceTargetScope(name, "", o.positional[0], workspacePackage)
		if err != nil {
			return err
		}
	}
	if name == "explain" && strings.ContainsRune(o.positional[0], '*') {
		return usageError("explain 需要具体包名或目标名，不接受 %q", o.positional[0])
	}

	dependencyEdit := name == "add" || name == "remove" || name == "lock"
	if dependencyEdit && o.values["env"] != "" {
		return standaloneEnvDependencyCommand(ctx, o.values["env"], name, o, inv.Executable, out, errOut)
	}
	cmakeEntry := name == "build" || name == "run"
	var root, activeMember string
	if cmakeEntry {
		mode := "auto"
		if o.values["cmake"] != "" {
			mode = model.BuildSystemCMakeNative
		}
		entry, err := selectProjectEntry(o.values["project"], mode)
		if err != nil {
			return err
		}
		if o.values["shared-cache"] != "" {
			cache, err := cacheDirectory(o.values["cache-dir"])
			if err != nil {
				return err
			}
			o.teamAccess, err = teamcache.Open(ctx, cmp.Or(entry.root, entry.source), cache, o.values["publish-cache"] != "")
			if err != nil {
				return err
			}
			defer releaseAfter(&resultErr, o.teamAccess.Close)
		}
		switch entry.mode {
		case model.BuildSystemCMakeNative:
			if err := o.selectEnvironment(entry.root); err != nil {
				return err
			}
			return buildCMakeProject(ctx, name, entry.source, inv.Executable, o, out, errOut)
		case model.BuildSystemCMakeExternal:
			return withHint(usageError("cpx %s 仅支持 cpx 和 cmake-native", name),
				"用 `cpx compiler configure --mode cmake-external` 配置外部构建，或本次加 `--cmake` 由 cpx 原生构建")
		}
		root, activeMember = entry.root, entry.member
	} else {
		root, activeMember, err = projectContext(o.values["project"])
	}

	if err != nil {
		if dependencyEdit && o.values["project"] == "" && errors.Is(err, errNoProject) && os.Getenv("CPX_ENV") != "" {
			return standaloneEnvDependencyCommand(ctx, os.Getenv("CPX_ENV"), name, o, inv.Executable, out, errOut)
		}
		return err
	}
	if len(o.cmakeDefinitions) != 0 {
		return usageError("-D 仅用于 CMake 原生构建；同时存在两种工程文件时请加 --cmake")
	}
	if active := os.Getenv("CPX_ENV"); dependencyEdit && active != "" && o.showProgress() {
		m, err := envshim.LoadMetadata(active)
		if err == nil && (m.Kind != "project" || !strings.EqualFold(filepath.Join(active, filepath.FromSlash(m.ProjectRoot)), root)) {
			fmt.Fprintf(errOut, "warning[ENV_STALE]: 本次操作使用工程清单 %s\n", filepath.Join(root, "cpx.toml"))
		}
	}
	// Without a named filter, explain must work even for a broken manifest.
	if !dependencyEdit && (name != "explain" || o.values["env-name"] != "") && o.values["all-targets"] == "" && exportOfflinePath == "" {
		if err := o.selectEnvironment(root); err != nil {
			return err
		}
	}
	if (name == "run" && o.vmOptions() || name == "test" && o.wasiOnlyOptions()) && !model.IsWASI(o.values["target"]) {
		return usageError("执行引擎、运行权限、线程上限和运行超时仅适用于 WASI 应用")
	}
	// Auto-infer workspace member from cwd when not explicitly specified.
	if activeMember != "" && o.values["project"] == "" {
		if (name == "add" || name == "remove") && o.values["package"] == "" {
			o.values["package"] = activeMember
		}
		if (name == "build" || name == "sync" || name == "run" || name == "test" || name == "tree" || name == "metadata" || name == "export" || name == "fetch" && o.values["all-targets"] == "") &&
			workspacePackage == "" && n == 0 {
			workspacePackage = activeMember
		}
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

	if name == "explain" {
		target := o.values["target"]
		if o.selection != nil {
			target = o.selection.Settings.Target
			o.values["profile"] = o.selection.Settings.Profile
		}
		if target != "" && !model.SupportedTarget(target) {
			return fmt.Errorf("TARGET_UNSUPPORTED: %s", target)
		}
		s, err := actioncache.ExplainFiltered(cache, root, o.positional[0], target, o.values["profile"])
		records := readCompatibility(root, o.positional[0], target, o.values["profile"])
		if err == nil && o.values["json"] != "" {
			report := newCommandResult("explain", "explain", target, o.values["profile"])
			report.Message = strings.TrimSuffix(s, "\n")
			report.Compatibility = records
			return writeJSON(out, report)
		}
		if err := writeResult(out, s, err); err != nil {
			return err
		}
		return printCompatibility(out, records)
	}

	opt, err := o.resolveOptions(ctx, cache)
	if err != nil {
		return err
	}
	var report resolve.ResolutionReport
	opt.Report, opt.Progress, opt.WorkspacePackage = &report, o.downloadProgress(errOut), workspacePackage
	if name == "add" {
		opt.Features = nil // add --features applies to the dependency, not the workspace root.
	}
	if opt.Target != "" && !model.SupportedTarget(opt.Target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", opt.Target)
	}
	lock := filepath.Join(root, "cpx.lock")
	switch name {
	case "fetch":
		return checkInputs(ctx, root, "", opt, o, out)
	case "add":
		err := resolve.AddDependencies(root, o.positional, opt, resolve.DependencyOptions{
			Package: o.values["package"], Path: o.values["path"], Public: o.values["public"] != "",
			Optional: o.values["optional"] != "", Features: o.features, When: o.when,
			Dev: o.values["dev"] != "",
		})
		err = maybeAutoRefreshProjectEnv(ctx, root, opt, o, inv.Executable, errOut, err)
		return writeDependencyResult(out, errOut, o, name, lock, report, err)
	case "remove":
		err := resolve.RemoveDependenciesWithOptions(root, o.positional, opt, resolve.DependencyOptions{
			Package: o.values["package"], Dev: o.values["dev"] != "",
		})
		err = maybeAutoRefreshProjectEnv(ctx, root, opt, o, inv.Executable, errOut, err)
		return writeDependencyResult(out, errOut, o, name, lock, report, err)
	case "lock":
		if o.values["dry-run"] != "" {
			err := resolve.PreviewLock(root, opt)
			return writeLockResult(out, errOut, o, lock, report, false, err)
		}
		checkOnly := o.values["check"] != "" || o.values["locked"] != "" || o.values["frozen"] != ""
		err := resolve.Refresh(root, opt)
		if !checkOnly {
			err = maybeAutoRefreshProjectEnv(ctx, root, opt, o, inv.Executable, errOut, err)
		}
		return writeLockResult(out, errOut, o, lock, report, checkOnly, err)
	case "metadata":
		graphs, err := resolve.Metadata(root, opt)
		if err != nil {
			return err
		}
		o.values["workspace-package"] = workspacePackage
		return printMetadata(out, root, opt.Profile, graphs, o)
	case "tree":
		graphs, err := resolve.Inspect(root, opt)
		if err != nil {
			return err
		}
		query := ""
		if n != 0 && !workspaceWildcard {
			query = o.positional[0]
		}
		topt := treeOptions{
			maxDepth: o.depth,
			hasDepth: o.hasDepth,
			invert:   o.values["invert"] != "",
		}
		if o.values["json"] != "" {
			return printTreeJSONWithOptions(out, graphs, query, topt)
		}
		return printTreeWithOptions(out, graphs, query, topt)
	case "export":
		if exportOfflinePath != "" {
			started := time.Now()
			path, err := resolve.ExportOffline(root, exportOfflinePath, opt)
			if err != nil {
				return err
			}
			if o.values["json"] != "" {
				res := newCommandResult("export", "offline-mirror", "", "")
				res.Path = path
				res.DurationMs = time.Since(started).Milliseconds()
				return writeJSON(out, res)
			}
			if o.showProgress() {
				ui := newTerminalUI(errOut, o.color)
				fmt.Fprintf(errOut, "已导出离线镜像，耗时 %s\n", ui.dim(formatDuration(time.Since(started))))
			}
			_, err = fmt.Fprintln(out, path)
			return err
		}
		return buildCommand(ctx, "export", "export", root, inv.Executable, o, opt, &report, out, errOut)
	case "sync":
		mode := "deps-only"
		if o.values["ide-only"] != "" {
			mode = "ide-only"
		}
		return buildCommand(ctx, "sync", mode, root, inv.Executable, o, opt, &report, out, errOut)
	case "build":
		mode := ""
		if o.values["bundle"] != "" {
			mode = "bundle"
		}
		return buildCommand(ctx, "build", mode, root, inv.Executable, o, opt, &report, out, errOut)
	default:
		return buildCommand(ctx, name, "", root, inv.Executable, o, opt, &report, out, errOut)
	}
}

func (o options) resolveOptions(ctx context.Context, cache string) (resolve.Options, error) {
	dir := cmp.Or(o.values["registry-dir"], os.Getenv("CPX_REGISTRY_DIR"))
	if dir != "" {
		absolute, err := filepath.Abs(dir)
		if err != nil {
			return resolve.Options{}, err
		}
		dir = absolute
	}
	return resolve.Options{
		Context:           ctx,
		Target:            o.values["target"],
		CrossCompile:      toolchain.SupportsCross(o.values["target"]),
		RegistryDir:       dir,
		CacheDir:          cache,
		Profile:           o.values["profile"],
		Prebuilt:          o.values["prebuilt"],
		Locked:            o.values["locked"] != "" || o.values["check"] != "",
		Frozen:            o.values["frozen"] != "",
		Offline:           o.values["offline"] != "",
		Fetch:             o.values["fetch"] != "",
		Features:          o.features,
		AllFeatures:       o.values["all-features"] != "",
		NoDefaultFeatures: o.values["no-default-features"] != "",
		Conditions:        o.conditions,
		WorkspacePackage:  o.values["workspace-package"],
		Upgrade:           o.values["upgrade"] != "",
		UpgradePackages:   o.upgradePackages,
	}, nil
}

func helpArgs(out io.Writer, colorMode string, long bool, args []string) error {
	switch len(args) {
	case 0:
		indexHelp(out, colorMode, long)
		return nil
	case 1:
		cmd, found := lookup(args[0])
		if !found {
			return withHint(usageError("未知命令 %q", args[0]), suggestCommand(args[0]))
		}
		commandHelp(out, cmd, colorMode, true)
		return nil
	case 2:
		cmd, found := lookup(args[0])
		if !found {
			return withHint(usageError("未知命令 %q", args[0]), suggestCommand(args[0]))
		}
		if len(cmd.subcommands) == 0 {
			return usageError("%s 没有子命令 %q", cmd.name, args[1])
		}
		sub, ok := lookupSubcommand(cmd, args[1])
		if !ok {
			return withHint(usageError("%s 未知子命令 %q", cmd.name, args[1]), suggestSubcommand(cmd.name, args[1], subcommandNames(cmd)))
		}
		commandHelp(out, sub, colorMode, true)
		return nil
	default:
		return usageError("help 最多接受命令名和子命令名")
	}
}

func initCommand(o options, out, errOut io.Writer) error {
	template, err := newProjectTemplate(o)
	if err != nil {
		return err
	}
	ui := newTerminalUI(errOut, o.color)
	if template.script {
		targetPath := ""
		if len(o.positional) == 1 {
			targetPath = o.positional[0]
		}
		file, err := createScriptFile(targetPath, template)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "已初始化脚本 %s\n", file); err != nil {
			return err
		}
		if o.showProgress() {
			rel := targetPath
			if rel == "" {
				rel = filepath.Base(file)
			}
			fmt.Fprintf(errOut, "  %s 运行 `cpx run %s` 即可直接编译执行\n", ui.boldCyan("hint:"), rel)
		}
		return nil
	}
	path, create := ".", initProject
	inNewDir := len(o.positional) == 1
	if inNewDir {
		path, create = o.positional[0], createProject
	}
	dir, pkgName, err := create(path, template)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "已初始化工程 %s（%s）\n", pkgName, dir); err != nil {
		return err
	}
	if o.showProgress() {
		next := "cpx run"
		if template.kind != "bin" {
			next = "cpx test"
		}
		if template.portable {
			next += " --env-name portable"
		}
		if inNewDir {
			next = fmt.Sprintf("cd %s && %s", o.positional[0], next)
		}
		fmt.Fprintf(errOut, "  %s 运行 `%s` 开始构建\n", ui.boldCyan("hint:"), next)
	}
	return nil
}

func validateLockOptions(o options) error {
	check := o.values["check"] != ""
	locked := o.values["locked"] != ""
	frozen := o.values["frozen"] != ""
	upgrade := o.values["upgrade"] != ""
	hasUpgradePkgs := len(o.upgradePackages) != 0
	if o.values["dry-run"] != "" && (check || locked || frozen) {
		return usageError("--dry-run 不能与 --check、--locked 或 --frozen 同时使用")
	}
	if check && frozen {
		return usageError("--check 和 --frozen 不能同时使用")
	}
	if (upgrade || hasUpgradePkgs) && (check || locked || frozen) {
		return usageError("--upgrade / --upgrade-package 不能与 --check、--locked 或 --frozen 同时使用")
	}
	if upgrade && hasUpgradePkgs {
		return usageError("--upgrade 和 --upgrade-package 不能同时使用")
	}
	return nil
}

func validateExportOptions(o options) (string, error) {
	output := o.values["output"]
	offlineMirror := o.values["offline-mirror"]
	if output == "" && offlineMirror == "" {
		return "", withHint(
			usageError("export 需要指定 -o/--output <目录> 或 --offline-mirror <路径>"),
			"导出库 SDK：`cpx export -o ../sdk`；导出离线注册表镜像：`cpx export --offline-mirror ./offline.zip`",
		)
	}
	if output != "" && offlineMirror != "" {
		return "", usageError("--output 和 --offline-mirror 不能同时使用")
	}
	if offlineMirror != "" {
		if len(o.positional) != 0 {
			return "", usageError("--offline-mirror 不接受位置目标")
		}
		allowed := []string{"offline-mirror", "project", "cache-dir", "registry-dir", "locked", "frozen", "offline", "fetch", "quiet", "json"}
		for _, key := range slices.Sorted(maps.Keys(o.values)) {
			if !slices.Contains(allowed, key) {
				return "", usageError("--offline-mirror 不接受 --%s", key)
			}
		}
	}
	return offlineMirror, nil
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
	if workspacePackage != "" && workspacePackage != member {
		return "", false, usageError("目标通配 %q 与 --workspace-package %q 的包名不同", selector, workspacePackage)
	}
	return member, true, nil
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

func cleanProjectCommand(ctx context.Context, o options, out io.Writer) error {
	root, err := projectRoot(o.values["project"])
	if err != nil {
		return err
	}
	if o.values["env"] != "" {
		if err := env.Clean(ctx, projectEnv(root, o.values["env-name"])); err != nil {
			return err
		}
		if o.values["quiet"] != "" {
			return nil
		}
		_, err := fmt.Fprintf(out, "已清理 %s 的虚拟环境。\n", root)
		return err
	}
	if o.values["dist"] != "" {
		busy, err := bundle.CleanDist(ctx, root)
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		if busy {
			return fmt.Errorf("WORKSPACE_BUSY: %s 的分发目录正在使用中", root)
		}
		if o.values["quiet"] == "" {
			_, err = fmt.Fprintf(out, "已清理 %s 的应用分发目录。\n", root)
			return err
		}
		return nil
	}
	if err := build.Clean(ctx, root); err != nil {
		return phase("CACHE_FAILED", err)
	}
	if o.values["quiet"] == "" {
		_, err = fmt.Fprintf(out, "已清理 %s 的构建视图、工作目录和 IDE 输出。\n", root)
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

func sourceFallbackNode(graphs []model.Graph, component string) string {
	id := ""
	for _, graph := range graphs {
		for _, node := range graph.Nodes {
			if node.Prebuilt == nil || !node.NativeSourcePinned {
				continue
			}
			_, matches := node.Prebuilt.Components[component]
			if !matches && node.Prebuilt.Package != component && !strings.HasPrefix(component, node.ID+"/") {
				continue
			}
			key := strings.TrimPrefix(node.ID, "host:")
			if id != "" && id != key {
				return ""
			}
			id = key
		}
	}
	return id
}

// A failed attempt releases its build view. Retry only a uniquely identified
// native package whose source is pinned in the lock used for this build.
func buildWithSourceFallback[T any](ctx context.Context, graphs []model.Graph, opt resolve.Options, cfg build.Options,
	o options, errOut io.Writer, attempt func(context.Context, []model.Graph, build.Options) (T, func() error, error)) (T, func() error, error) {
	for {
		result, release, err := attempt(ctx, graphs, cfg)
		if err == nil {
			return result, release, nil
		}
		var mismatch *model.PrebuiltMismatch
		id := ""
		if o.cmakeGraphs == nil && cmp.Or(opt.Prebuilt, "auto") == "auto" && errors.As(err, &mismatch) {
			id = sourceFallbackNode(graphs, mismatch.Component)
		}
		if id == "" || opt.SourceFallbacks[id] {
			recordCompatibility(cfg.Root, cfg.Target, cfg.Profile, "rejected", err)
			return result, nil, phase("BUILD_FAILED", err)
		}
		if opt.SourceFallbacks == nil {
			opt.SourceFallbacks = make(map[string]bool)
		}
		opt.SourceFallbacks[id] = true
		opt.Locked = !opt.Frozen
		graphs, err = resolve.Project(cfg.Root, opt)
		if err != nil {
			return result, nil, err
		}
		recordCompatibility(cfg.Root, cfg.Target, cfg.Profile, "source-fallback", mismatch)
		if o.values["verbose"] != "" && o.showProgress() {
			fmt.Fprintf(errOut, "%s；使用锁定源码构建 %s\n", mismatch, id)
		}
	}
}

func buildCommand(ctx context.Context, name, mode, root, executable string, o options, opt resolve.Options, resReport *resolve.ResolutionReport, out, errOut io.Writer) (resultErr error) {
	if o.checkedCompiler == nil {
		if err := o.selectLocalCompiler(ctx, root, &opt, errOut); err != nil {
			return err
		}
		if o.checkedCompiler != nil {
			defer releaseAfter(&resultErr, o.checkedCompiler.Close)
		}
	}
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
	if name == "sync" && mode == "deps-only" && o.cmakeGraphs == nil {
		// Refresh after publishing and releasing the build view, before JSON success.
		defer func(original resolve.Options) {
			resultErr = maybeAutoRefreshProjectEnv(ctx, root, original, o, executable, errOut, resultErr)
		}(opt)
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
	graphs := o.cmakeGraphs
	if graphs == nil {
		var err error
		opt.SelectTarget = buildTargetFilter(name, selected)
		done := timings.Start(ctx, timings.Resolve)
		graphs, err = resolve.Project(root, opt)
		done()
		if err != nil {
			recordCompatibility(root, cmp.Or(opt.Target, toolchain.HostTarget()), opt.Profile, "rejected", err)
			return err
		}
	} else {
		graphs = selectGraphs(graphs, name, mode, selected)
	}
	if resReport != nil && resReport.LockChanged && o.showProgress() && (name != "run" || o.values["verbose"] != "") {
		writeResolutionSummary(errOut, o.color, *resReport, false)
	}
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
	if !canBuildHere(target) {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: 当前发行文件提供 %s 工具链，请在 %s 主机上构建", toolchain.HostTarget(), target)
	}
	if toolchain.IsCross(target) && (name == "run" || name == "test" && o.values["no-run"] == "") {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s 产物无法在当前主机上运行，请使用 cpx build 或 cpx test --no-run", target)
	}
	if err := ctx.Err(); err != nil {
		return phase("BUILD_FAILED", err)
	}
	pinRoot := cmp.Or(o.compilerRoot, root)
	tools := o.checkedCompiler
	if tools == nil || tools.Target != target {
		if err := toolchain.RequirePin(pinRoot, opt.CacheDir, target, nil); err != nil {
			return err
		}
		var err error
		done := timings.Start(ctx, timings.Toolchain)
		tools, err = toolchain.OpenFrom(ctx, opt.CacheDir, target, o.values["verify-toolchain"] != "", toolchain.Source{Fetch: opt.Fetch && !opt.Offline && !opt.Frozen}, o.toolchainProgress(errOut))
		done()
		if err != nil {
			if errors.Is(err, toolchain.ErrUntrusted) {
				return phase("ARTIFACT_UNTRUSTED", err)
			}
			return phase("TOOLCHAIN_MISSING", err)
		}
		defer releaseAfter(&resultErr, tools.Close)
	}
	if err := toolchain.RequirePin(pinRoot, opt.CacheDir, target, tools); err != nil {
		return err
	}
	var shared *teamcache.Client
	if o.teamAccess != nil {
		if !tools.LeasedRelease() {
			return usageError("--shared-cache 仅支持发行版管理的原生工具链和交叉工具链")
		}
		var err error
		shared, err = o.teamAccess.Client(tools.ID)
		if err != nil {
			return err
		}
		ctx = shared.Context(ctx)
	}
	autoIDE := (name == "sync" || name == "build" || name == "run" || name == "test") &&
		mode != "ide-only" && o.values["no-ide"] == ""
	var activateView func() error
	progress, finishProgress := o.buildProgress(errOut, name == "run")
	buildOpt := build.Options{
		DeferView:        func(activate func() error) { activateView = activate },
		Root:             root,
		Target:           target,
		Profile:          opt.Profile,
		CacheDir:         opt.CacheDir,
		Tools:            tools,
		SyncOnly:         mode == "ide-only",
		DependenciesOnly: mode == "deps-only",
		AutoIDE:          autoIDE,
		Export:           mode == "export",
		Jobs:             o.jobs,
		Progress:         progress,
		AllowNativeTools: o.values["allow-native-tools"] != "",
		IDEReplay:        ideReplayCommand(executable, root, target, selected, o, opt),
		SBOM:             o.values["sbom"] != "",
		CMakeBridge:      mode == "export" && o.values["cmake"] != "",
	}
	if model.IsWASI(target) && (name == "run" || name == "test" && o.values["no-run"] == "") {
		buildOpt.PreparedWASI = &wasirun.PreparedModules{}
		defer releaseAfter(&resultErr, buildOpt.PreparedWASI.Close)
	}
	if resReport != nil {
		buildOpt.LockSHA256 = resReport.LockSHA256
	}
	products, releaseView, err := buildWithSourceFallback(ctx, graphs, opt, buildOpt, o, errOut, build.BuildLeasedContext)
	if err != nil {
		return err
	}
	finishProgress()
	if releaseView != nil {
		defer releaseAfter(&resultErr, releaseView)
	}
	commitBuild := func() error {
		if commitLock != nil {
			return commitLock(activateView)
		}
		if activateView != nil {
			return phase("BUILD_FAILED", activateView())
		}
		return nil
	}
	var published bool
	defer func() {
		if resultErr == nil && !published {
			resultErr = commitBuild()
		}
	}()
	report := newCommandResult(name, mode, target, opt.Profile)
	if shared != nil {
		stats := shared.Stats()
		report.SharedCache = stats
		if !jsonOutput && o.showProgress() {
			fmt.Fprintf(errOut, "Team 共享缓存  命中 %d  未命中 %d  新发布 %d\n", stats.Hits, stats.Misses, stats.Published)
		}
	}
	if tools.Local != nil {
		report.Compiler = tools.Local
		report.ToolchainDigest = tools.ID
	}
	report.DurationMs = time.Since(started).Milliseconds()
	switch mode {
	case "export":
		prefix, err := filepath.Abs(o.values["output"])
		if err != nil {
			return err
		}
		installed, err := build.ExportContext(ctx, products, prefix)
		if err != nil {
			return phase("BUILD_FAILED", err)
		}
		if jsonOutput {
			report.Path = installed
			report.DurationMs = time.Since(started).Milliseconds()
			return writeJSON(out, report)
		}
		if o.showProgress() {
			ui := newTerminalUI(errOut, o.color)
			fmt.Fprintf(errOut, "已导出 SDK 安装前缀，耗时 %s\n", ui.dim(formatDuration(time.Since(started))))
		}
		_, err = fmt.Fprintln(out, installed)
		return err
	case "deps-only":
		idePath := filepath.Join(root, ".cpx", "ide", "compile_commands.json")
		if autoIDE {
			report.Path = idePath
		}
		if jsonOutput {
			return writeJSON(out, report)
		}
		if o.showProgress() {
			ui := newTerminalUI(errOut, o.color)
			if autoIDE {
				fmt.Fprintf(errOut, "已同步依赖与编译数据库（%s · %s），耗时 %s\n", target, opt.Profile, ui.dim(formatDuration(time.Since(started))))
			} else {
				fmt.Fprintf(errOut, "已同步依赖（%s · %s），耗时 %s\n", target, opt.Profile, ui.dim(formatDuration(time.Since(started))))
			}
		}
		return nil
	case "ide-only":
		report.Path = filepath.Join(root, ".cpx", "ide", "compile_commands.json")
		if jsonOutput {
			return writeJSON(out, report)
		}
		if o.showProgress() {
			ui := newTerminalUI(errOut, o.color)
			fmt.Fprintf(errOut, "已更新编译数据库，耗时 %s\n", ui.dim(formatDuration(time.Since(started))))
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
	runner := productRunner{
		executable: executable, root: root, target: target, tools: tools, args: o.forward,
		grants: o.grants, maxThreads: o.maxThreads, engine: wasirun.Engine(o.values["engine"]), prepared: buildOpt.PreparedWASI,
	}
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
			if o.releaseScript != nil {
				if err := commitBuild(); err != nil {
					return err
				}
				published = true
				if err := o.releaseScript(); err != nil {
					return err
				}
			}
			_, _, err := runner.execute(ctx, name, p, "", os.Stdin, o.timeout, out, errOut)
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
		report.DurationMs = time.Since(started).Milliseconds()
		report.Timings = timings.Milliseconds(ctx)
		return writeJSON(out, report)
	}
	return nil
}

// Multiple independent task graphs can run in a single build. Only the
// caller knows when all phases have completed successfully.
func (o options) buildProgress(w io.Writer, silentOnWarm bool) (func(build.Event), func()) {
	if !o.showProgress() {
		return nil, func() {}
	}
	started := time.Now()
	ui := newTerminalUI(w, o.color)
	hits := 0
	executed := 0
	verbose := o.values["verbose"] != ""
	return func(e build.Event) {
			if e.Hit {
				hits++
			} else {
				executed++
			}
			if !e.Hit || verbose {
				suffix := ""
				if e.Hit {
					suffix = ui.dim("（缓存命中）")
				}
				fmt.Fprintf(w, "%s %s %s%s\n", ui.dim(fmt.Sprintf("[%d/%d]", e.Completed, e.Total)), e.Kind, e.Name, suffix)
			}
		}, func() {
			if hits+executed == 0 || silentOnWarm && executed == 0 && !verbose {
				return
			}
			elapsed := ui.dim(formatDuration(time.Since(started)))
			if executed == 0 {
				fmt.Fprintf(w, "已是最新（缓存命中 %d/%d），耗时 %s\n", hits, hits+executed, elapsed)
			} else {
				fmt.Fprintf(w, "构建完成（执行 %d 个动作，缓存命中 %d 个），耗时 %s\n", executed, hits, elapsed)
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
	ui := newTerminalUI(w, o.color)
	return func(e registry.FetchProgress) {
		if e.Done {
			if ui.tty {
				ui.clearStatusLine()
			}
			fmt.Fprintf(w, "已下载 %q（%s）\n", e.Label, ui.dim(formatBytes(e.Downloaded)))
			return
		}
		var line string
		if e.Total < 0 {
			line = fmt.Sprintf("下载 %q（%s）", e.Label, formatBytes(e.Downloaded))
		} else {
			line = fmt.Sprintf("下载 %q（%s / %s）", e.Label, formatBytes(e.Downloaded), formatBytes(e.Total))
		}
		ui.statusLine(line)
	}
}

func (o options) toolchainProgress(w io.Writer) func(toolchain.InstallEvent) {
	if !o.showProgress() {
		return nil
	}
	ui := newTerminalUI(w, o.color)
	return func(e toolchain.InstallEvent) {
		label, operation := "内置工具链", "正在首次解包内置工具链"
		if e.External {
			label, operation = "独立工具链", "正在解包独立工具链"
		}
		if e.Done {
			if ui.tty {
				ui.clearStatusLine()
			}
			fmt.Fprintf(w, "%s已就绪（%s），耗时 %s\n", label, e.Target, ui.dim(formatDuration(e.Duration)))
			return
		}
		if e.Files == 0 {
			ui.statusLine(fmt.Sprintf("%s（%s）...", operation, e.Target))
			return
		}
		if ui.tty {
			ui.statusLine(fmt.Sprintf("%s（%s） %d/%d...", operation, e.Target, e.Files, e.Total))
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
	args := []string{executable, "sync"}
	if selected != "" {
		args = append(args, selected)
	}
	args = append(args, "--ide-only", "--project", root, "--target", target, "--profile", opt.Profile, "--cache-dir", opt.CacheDir)
	if compiler := o.values["compiler"]; compiler != "" {
		args = append(args, "--compiler", compiler)
	}
	if opt.Locked {
		args = append(args, "--locked")
	} else if opt.Frozen {
		args = append(args, "--frozen")
	}
	if opt.Offline {
		args = append(args, "--offline")
	} else if opt.Fetch {
		args = append(args, "--fetch")
	}
	if opt.RegistryDir != "" {
		args = append(args, "--registry-dir", opt.RegistryDir)
	}
	if opt.Prebuilt != "" {
		args = append(args, "--prebuilt", opt.Prebuilt)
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

func buildTargetFilter(command, selected string) func(pkg, name, kind string) bool {
	member, workspaceWildcard := strings.CutSuffix(selected, "/*")
	skipTests := (command == "build" || command == "export") && (selected == "" || workspaceWildcard)
	return func(pkg, name, kind string) bool {
		if workspaceWildcard {
			if pkg != member {
				return false
			}
		} else if selected != "" && selected != name && selected != pkg+"/"+name {
			return false
		}
		return (command != "run" || kind == "bin") && (command != "test" || kind == "test") && (!skipTests || kind != "test")
	}
}

func selectGraphs(graphs []model.Graph, command, mode, selected string) []model.Graph {
	result := make([]model.Graph, 0, len(graphs))
	matches := buildTargetFilter(command, selected)
	for _, graph := range graphs {
		root := graph.Nodes[graph.Root]
		if root == nil || root.Manifest == nil {
			continue
		}
		for _, t := range root.Manifest.Targets {
			if t.Name != graph.TargetName || !matches(root.Manifest.Package.Name, t.Name, t.Kind) {
				continue
			}
			result = append(result, graph)
			break
		}
	}
	return result
}
