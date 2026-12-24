// Package cli 解析 cpx 命令并协调工作区、依赖解析、构建与执行。
// 命令结果和进度诊断分别写入调用方提供的输出流，退出状态由入口程序根据错误分类决定。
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

	"kaede/internal/actioncache"
	"kaede/internal/build"
	"kaede/internal/bundle"
	"kaede/internal/env"
	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/notices"
	"kaede/internal/platform"
	"kaede/internal/registry"
	"kaede/internal/resolve"
	"kaede/internal/timings"
	"kaede/internal/toolchain"
	"kaede/internal/version"
	"kaede/internal/wasirun"
)

// phaseError 为底层未带诊断码的错误记录失败阶段。保留原始错误链，
// 便于上层提取更具体的原因。
type phaseError struct {
	code string
	err  error
}

// TargetError 在解析完成后的错误中保留已选目标三元组及请求的构建目标，
// 供诊断输出补充上下文。
type TargetError struct {
	Triple, Subject string
	cause           error
}

// Error 沿用底层错误文本，目标信息由展示层统一补充。
func (e *TargetError) Error() string { return e.cause.Error() }

// Unwrap 允许调用方继续匹配目标选择之后发生的具体错误。
func (e *TargetError) Unwrap() error { return e.cause }

// Error 将阶段代码与可读错误分开，避免阶段名称掩盖底层诊断。
func (e *phaseError) Error() string { return e.err.Error() }

// Unwrap 暴露原始错误，使分类逻辑可以穿过阶段包装检查原因。
func (e *phaseError) Unwrap() error { return e.err }

// phase 仅给非空错误补充阶段信息，成功路径仍返回 nil。
func phase(code string, err error) error {
	if err == nil {
		return nil
	}
	return &phaseError{code, err}
}

// diagnostic 从诊断首行提取以大写字母开头的候选代码。
// 只有能映射到已知退出状态的匹配才会生效。
var diagnostic = regexp.MustCompile(`(?:^|[[:space:]])([A-Z][A-Z0-9_]+):`)

// Classify 将诊断映射为对外约定的退出状态。优先采用错误链中明确的诊断码，
// 例如构建阶段也可能报告归档校验失败。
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

// diagnosticCode 从外向内查找可识别的诊断码。
// 遇到 errors.Join 合并的错误时按各分支原有顺序查找。
func diagnosticCode(err error) string {
	for err != nil {
		// 只解析每层错误的首行，避免把后续编译器输出或引用的源码误当作 cpx 诊断码。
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

// statusFor 按参数与配置、资源缺失、完整性失败、执行失败划分退出状态。
// 零值表示代码未被识别，供上层继续查找。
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

// DiagnosticSummary 为诊断选择简短的中文标题。
// 具体错误码和编译器、系统或解析器给出的细节由调用方另行输出。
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

// Run 在没有外部取消信号时运行一条命令，保留标准输出和诊断输出的独立通道。
func Run(args []string, out, errOut io.Writer) error {
	return RunContext(context.Background(), args, out, errOut)
}

// RunContext 提取全局参数并将可取消的上下文传给命令执行层，解析失败时不会启动后续工作。
func RunContext(ctx context.Context, args []string, out, errOut io.Writer) error {
	inv, err := ParseInvocation(args)
	if err != nil {
		return err
	}
	return inv.RunContext(ctx, out, errOut)
}

// RunContext 分发已解析的调用。先处理无需工程的命令，再定位工程与环境，
// 最后在共享缓存租约内执行依赖或构建操作。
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
	// 带子命令的入口各自解析下一层选项，不能先用顶层选项表消费它们的参数。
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
	// 守护进程收到的请求要恢复客户端提供的上下文。只有普通客户端才按 --daemon 转发，
	// 避免请求被再次转发。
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
			return usageError("用法  kaede %s", cmd.usage)
		}
		if o.values["json"] != "" {
			return writeJSON(out, map[string]string{
				"version": version.String(),
				"edition": version.Edition,
				"host":    toolchain.HostTarget(),
			})
		}
		_, err := fmt.Fprintf(out, "kaede %s (%s)\n", version.String(), toolchain.HostTarget())
		return err
	}
	switch name {
	case "venv":
		return venvCommand(ctx, o, inv.Executable, out, errOut)
	case "exec", "shell":
		return envExecute(ctx, name, o, inv.Executable, out, errOut)
	}
	// 直接执行已有模块时没有工程解析阶段，逐项限制可用参数，防止构建或依赖选项被悄悄忽略。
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
	// 脚本自带依赖声明。先分流脚本的编辑与运行命令，避免要求脚本所在目录必须有工程清单。
	if (name == "add" || name == "remove") && o.values["script"] != "" {
		if name == "add" && len(o.positional) == 0 && o.values["path"] == "" {
			return usageError("用法  kaede %s", cmd.usage)
		}
		if name == "add" && o.values["path"] != "" && len(o.positional) > 1 {
			return usageError("--path 一次只能添加一个本地包")
		}
		if name == "remove" && len(o.positional) == 0 {
			return usageError("用法  kaede %s", cmd.usage)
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
				"示例：`kaede run --with curated/fmt hello.cpp`",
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
		return usageError("用法  kaede %s", cmd.usage)
	}

	switch name {
	case "init":
		return initCommand(o, out, errOut)
	case "clean":
		return cleanProjectCommand(ctx, o, out)
	}

	// 在打开工作区和缓存前检查命令特有的参数组合，减少无效请求产生的磁盘操作。
	if name == "metadata" && o.values["format-version"] != "1" && o.values["format-version"] != "2" {
		return usageError("metadata 需要 --format-version 1 或 2")
	}
	if name == "build" && o.values["sbom"] != "" && o.values["bundle"] == "" {
		return usageError("--sbom 需要同时指定 --bundle（导出库物料清单请使用 kaede export -o <目录> --sbom）")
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
	// build 和 run 可以从工程清单或 CMake 入口启动。其余命令仍按 cpx 工作区规则寻找根目录。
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
		switch entry.mode {
		case model.BuildSystemCMakeNative:
			if err := o.selectEnvironment(entry.root); err != nil {
				return err
			}
			return buildCMakeProject(ctx, name, entry.source, inv.Executable, o, out, errOut)
		case model.BuildSystemCMakeExternal:
			return withHint(usageError("kaede %s 仅支持 cpx 和 cmake-native", name),
				"用 `kaede compiler configure --mode cmake-external` 配置外部构建，或本次加 `--cmake` 由 cpx 原生构建")
		}
		root, activeMember = entry.root, entry.member
	} else {
		root, activeMember, err = projectContext(o.values["project"])
	}

	if err != nil {
		// 仅在没有显式工程且确实未发现工程时回退到激活的独立环境。损坏的工程不能被环境回退掩盖。
		if dependencyEdit && o.values["project"] == "" && errors.Is(err, errNoProject) && os.Getenv("KAEDE_ENV") != "" {
			return standaloneEnvDependencyCommand(ctx, os.Getenv("KAEDE_ENV"), name, o, inv.Executable, out, errOut)
		}
		return err
	}
	if len(o.cmakeDefinitions) != 0 {
		return usageError("-D 仅用于 CMake 原生构建；同时存在两种工程文件时请加 --cmake")
	}
	if active := os.Getenv("KAEDE_ENV"); dependencyEdit && active != "" && o.showProgress() {
		m, err := envshim.LoadMetadata(active)
		if err == nil && (m.Kind != "project" || !strings.EqualFold(filepath.Join(active, filepath.FromSlash(m.ProjectRoot)), root)) {
			fmt.Fprintf(errOut, "warning[ENV_STALE]: 本次操作使用工程清单 %s\n", filepath.Join(root, "kaede.toml"))
		}
	}
	// 未指定命名环境的 explain 直接读取历史记录，即使当前清单损坏也应能解释上次构建。
	if !dependencyEdit && (name != "explain" || o.values["env-name"] != "") && o.values["all-targets"] == "" && exportOfflinePath == "" {
		if err := o.selectEnvironment(root); err != nil {
			return err
		}
	}
	if (name == "run" && o.vmOptions() || name == "test" && o.wasiOnlyOptions()) && !model.IsWASI(o.values["target"]) {
		return usageError("执行引擎、运行权限、线程上限和运行超时仅适用于 WASI 应用")
	}
	// 仅在没有显式指定工程时从当前目录推断成员。编辑依赖与选择构建目标使用不同的成员参数。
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
	// 保持共享租约直到命令及其延迟清理结束，防止并发清理删除仍在使用的源码或工具链。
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
		opt.Features = nil // add 的特性参数属于新增依赖，不应传给工作区根包。
	}
	if opt.Target != "" && !model.SupportedTarget(opt.Target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", opt.Target)
	}
	lock := filepath.Join(root, "kaede.lock")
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
		// 预览只计算锁文件变化。检查模式也不自动刷新项目环境，以免只读校验触发额外写入。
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

// resolveOptions 将 CLI 选项转换为解析器输入。显式仓库目录优先于环境变量，
// 进入解析器之前固定成绝对路径。
func (o options) resolveOptions(ctx context.Context, cache string) (resolve.Options, error) {
	dir := cmp.Or(o.values["registry-dir"], os.Getenv("KAEDE_REGISTRY_DIR"))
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

// helpArgs 按命令路径深度选择总览、命令或子命令帮助。未知名称沿用实际执行时的拼写提示。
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

// initCommand 根据模板创建脚本、初始化当前目录或创建新工程，
// 按产物种类给出首次运行或测试命令。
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
			fmt.Fprintf(errOut, "  %s 运行 `kaede run %s` 即可直接编译执行\n", ui.boldCyan("hint:"), rel)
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
		next := "kaede run"
		if template.kind != "bin" {
			next = "kaede test"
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

// validateLockOptions 在读锁前排除互斥的预览、校验和升级模式，
// 避免同一次操作既要求保持锁定又要求重新选版。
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

// validateExportOptions 区分 SDK 安装前缀与离线镜像两种导出模式。只有后者返回非空路径，
// 并受单独的选项白名单约束。
func validateExportOptions(o options) (string, error) {
	output := o.values["output"]
	offlineMirror := o.values["offline-mirror"]
	if output == "" && offlineMirror == "" {
		return "", withHint(
			usageError("export 需要指定 -o/--output <目录> 或 --offline-mirror <路径>"),
			"导出库 SDK：`kaede export -o ../sdk`；导出离线注册表镜像：`kaede export --offline-mirror ./offline.zip`",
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

// workspaceTargetScope 从“包名/*”中提取工作区作用范围并检查与显式成员是否冲突。
// tree 的路径身份保留给依赖查询处理。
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

// writeResult 仅在上游操作成功时输出结果，避免在已有换行的文本后额外空一行。
func writeResult(out io.Writer, s string, err error) error {
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, strings.TrimSuffix(s, "\n"))
	return err
}

// releaseAfter 供 defer 合并租约释放失败和原有错误，
// 保留主操作的诊断以及清理阶段的失败原因。
func releaseAfter(result *error, release func() error) {
	if err := release(); err != nil {
		*result = errors.Join(*result, phase("CACHE_FAILED", err))
	}
}

// cleanProjectCommand 按选项分别清理项目环境、分发目录或构建输出。
// 分发目录仍在使用时报告工作区忙，避免影响运行中的产物。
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

// maxAge 解析缓存保留时长，未指定时使用 30 天。将天折算为小时后再乘 24，
// 乘法前先排除负值和溢出。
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

// sourceFallbackNode 在所有目标图中查找可由锁定源码重建的预编译组件。
// 去掉宿主前缀后仍对应多个包时放弃自动回退。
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

// buildWithSourceFallback 仅在自动选择预编译产物、组件归属唯一且源码已锁定时重试。
// 失败的构建尝试会释放自身视图，成功后的释放函数交给调用方。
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
		// 为每个包最多回退一次。重解析沿用冻结或锁定模式，防止一次兼容性重试顺带更新依赖版本。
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

// buildCommand 汇合构建、同步、导出、运行和测试的公共流程。构建前选定目标和工具链，
// 构建后由各命令消费产物，再按结果提交锁与视图。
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
		// 先缓冲 JSON，等锁文件和构建视图提交成功后再输出。
		// 已完成的测试即使有失败用例也要给调用方完整报告。
		defer func() {
			if (resultErr == nil || completedTestFailure) && report.Len() != 0 {
				_, err := report.WriteTo(destination)
				resultErr = errors.Join(resultErr, err)
			}
		}()
	}
	if name == "sync" && mode == "deps-only" && o.cmakeGraphs == nil {
		// defer 按逆序执行，先提交并释放构建视图，再刷新项目环境，最后才输出成功报告。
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
	// 解析器可能为多个源码对象持有租约。让它们覆盖整个构建和产物使用过程，
	// 并按取得顺序的逆序释放。
	var sourceLeases []func() error
	opt.HoldSource = func(close func() error) { sourceLeases = append(sourceLeases, close) }
	defer func() {
		for i := len(sourceLeases) - 1; i >= 0; i-- {
			releaseAfter(&resultErr, sourceLeases[i])
		}
	}()
	// 暂存解析器给出的提交函数，将锁文件写入推迟到构建视图可发布时，避免失败构建提前改变锁。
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
		// 未点名具体测试时，空测试集也能形成一次完整报告。这里没有构建视图，直接提交可能更新的锁。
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
	// run 只允许执行一个目标。显式的非通配选择若命中多个成员，也要让用户用完整目标名消除歧义。
	if len(graphs) > 1 && (name == "run" || selected != "" && !workspaceWildcard) {
		var targets []string
		for _, graph := range graphs {
			pkg := graph.Nodes[graph.Root].Manifest.Package.Name
			targets = append(targets, pkg+"/"+graph.TargetName)
		}
		slices.Sort(targets)
		return usageError("多个目标匹配（%s），请指定完整目标名，例如 kaede %s %s", strings.Join(slices.Compact(targets), "、"), name, targets[0])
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
		return fmt.Errorf("TARGET_UNSUPPORTED: %s 产物无法在当前主机上运行，请使用 kaede build 或 kaede test --no-run", target)
	}
	if err := ctx.Err(); err != nil {
		return phase("BUILD_FAILED", err)
	}
	// 编译器绑定可能来自脚本或外部工程。工具链打开前先检查绑定要求，取得实例后再核对实际身份。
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
	// 为即将执行的 WASI 产物保留已准备的模块，构建与运行完成后统一释放。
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
	// 锁提交函数可以同时激活视图。没有待提交的锁时只执行视图切换，正常返回才触发默认提交。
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
		idePath := filepath.Join(root, ".kaede", "ide", "compile_commands.json")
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
		report.Path = filepath.Join(root, ".kaede", "ide", "compile_commands.json")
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
	// 分发目录以应用名为键，创建任何目录前先排除不区分大小写的同名目标，
	// 避免多个工作区成员共享输出位置。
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
				// 脚本执行前先提交可复用的构建结果并释放脚本租约，避免用户程序运行期间一直占用脚本工程。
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

// buildProgress 返回动作事件处理器和最终汇总函数。一次构建可能包含多个独立任务图，
// 只有调用方知道何时能输出整次构建的统计。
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

// showProgress 统一判断是否输出面向终端的进度，避免静默模式和结构化结果中混入过程信息。
func (o options) showProgress() bool {
	return !o.structured && o.values["quiet"] == "" && o.values["json"] == ""
}

// downloadProgress 构造下载回调。总长度未知时只展示已接收字节数，
// 完成后清除动态状态行并保留最终记录。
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

// toolchainProgress 分别展示内置与独立工具链的解包进度，逐文件进度只刷新交互终端，
// 完成时报告目标和耗时。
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

// nativeFailureCode 根据当前命令标记执行前取消等失败，
// 使运行、测试和一般构建得到各自的诊断码。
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

// ideReplayCommand 生成 IDE 刷新编译数据库所需的 sync 参数，
// 沿用当前目标、工具链和解析约束，按名称排序条件以保持结果稳定。
func ideReplayCommand(executable, root, target, selected string, o options, opt resolve.Options) []string {
	if executable == "" {
		executable = "kaede"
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

// buildTargetFilter 将包名、目标名及命令类型合并成筛选条件。默认构建和导出跳过测试，
// 显式点名时仍可选择测试目标。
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

// selectGraphs 对已有的工程图应用与解析阶段相同的目标筛选规则，
// 跳过缺少根清单或找不到目标声明的图。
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
