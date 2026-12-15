package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/toolchain"
)

type compilerResult struct {
	Version         string               `json:"version,omitempty"`
	CRT             string               `json:"crt,omitempty"`
	CheckCached     bool                 `json:"check_cached"`
	Operation       string               `json:"operation"`
	Compiler        *toolchain.Candidate `json:"compiler,omitempty"`
	Mode            string               `json:"mode"`
	Project         string               `json:"project"`
	Target          string               `json:"target"`
	Profile         string               `json:"profile"`
	Toolchain       string               `json:"toolchain"`
	ToolchainDigest string               `json:"toolchain_digest"`
	CC              string               `json:"cc"`
	CXX             string               `json:"cxx"`
	CCArgs          []string             `json:"cc_args,omitempty"`
	CXXArgs         []string             `json:"cxx_args,omitempty"`
	Environment     string               `json:"environment,omitempty"`
	ToolchainFile   string               `json:"cmake_toolchain_file,omitempty"`
	Generator       string               `json:"generator,omitempty"`
	BuildDir        string               `json:"build_dir,omitempty"`
	CompileCommands string               `json:"compile_commands,omitempty"`
}

func compilerCommand(ctx context.Context, cmd command, args []string, inv Invocation, out, errOut io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		commandHelp(out, cmd, inv.Color, len(args) == 1 && args[0] == "--help")
		return nil
	}
	sub, ok := lookupSubcommand(cmd, args[0])
	if !ok {
		return withHint(usageError("compiler 未知子命令 %q", args[0]), suggestSubcommand("compiler", args[0], subcommandNames(cmd)))
	}
	o, err := parse(sub, args[1:])
	if err != nil {
		return err
	}
	o.color, o.structured = inv.Color, inv.JSON
	if o.help {
		commandHelp(out, sub, inv.Color, o.helpLong)
		return nil
	}
	switch sub.name {
	case "configure", "check", "prepare", "repair", "pin", "unpin":
	default:
		return localCompilerCommand(ctx, sub.name, o, out, errOut)
	}
	if len(o.positional) != 0 {
		return usageError("用法 cpx %s", sub.usage)
	}
	return configureCompiler(ctx, sub.name, o, inv.Executable, out, errOut)
}

func configureCompiler(ctx context.Context, operation string, o options, executable string, out, errOut io.Writer) (resultErr error) {
	entry, err := compilerProject(o)
	if err != nil {
		return err
	}
	mode, source, root := entry.mode, entry.source, entry.root
	if err := o.selectEnvironment(root); err != nil {
		return err
	}
	if operation == "unpin" {
		return unpinCompiler(ctx, source, o, out)
	}
	if _, err := model.ReadToolchainPins(source); err != nil {
		return err
	}
	if len(o.cmakeDefinitions) != 0 && mode != model.BuildSystemCMakeNative {
		return usageError("-D 仅用于 cpx 原生读取 CMake 工程")
	}
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	if !model.SupportedTarget(opt.Target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", opt.Target)
	}
	if !canBuildHere(opt.Target) {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: 当前发行文件只提供 %s 工具链", toolchain.HostTarget())
	}
	if !model.ValidName(opt.Profile) {
		return usageError("无效的构建配置 %q", opt.Profile)
	}
	opt.WorkspacePackage = cmp.Or(opt.WorkspacePackage, entry.member)
	profile, err := compilerProfile(entry.root, opt.Profile, opt.WorkspacePackage)
	if err != nil {
		return err
	}
	o.probeProfile = &profile
	o.repairSnapshot = operation == "repair"
	if (mode == "env" || mode == model.BuildSystemCMakeExternal) && root != "" {
		opt.WorkspacePackage, err = envMember(root, opt.WorkspacePackage)
		if err != nil {
			return err
		}
	}
	if opt.WorkspacePackage != "" && !model.ValidName(opt.WorkspacePackage) {
		return usageError("无效的工作区成员 %q", opt.WorkspacePackage)
	}
	var cmake cmakeConfig
	// Starting the host's CMake executes project scripts. Require a direct author
	// invocation, and only prepare the toolchain for an offline request.
	runCMake := o.values["mode"] == model.BuildSystemCMakeExternal && !opt.Offline && !opt.Frozen
	if o.values["generator"] != "" && !runCMake {
		return usageError("--generator 需要显式 --mode cmake-external，且不能与 --offline 或 --frozen 同用")
	}
	if runCMake {
		cmake, err = findCMake(o.values["generator"])
		if err != nil {
			return err
		}
	}
	ctx, release, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	if mode == model.BuildSystemCPX || mode == model.BuildSystemCMakeNative || operation != "configure" {
		if err := o.selectLocalCompiler(ctx, source, &opt, errOut); err != nil {
			return err
		}
		if o.checkedCompiler != nil {
			defer releaseAfter(&resultErr, o.checkedCompiler.Close)
		}
	} else if s := o.values["compiler"]; s != "" && s != "default" && s != "bundled" {
		return usageError("本机编译器可用于 cpx 或 cmake-native 工程，外部环境使用默认工具链")
	}
	if mode == model.BuildSystemCMakeNative && operation == "configure" {
		root = source
		o.cmakeGraphs, err = loadCMakeGraphs(ctx, source, o, opt)
		if err != nil {
			return err
		}
	}
	opt.Context, opt.Progress = ctx, o.downloadProgress(errOut)
	tools := o.checkedCompiler
	origin := toolchain.Source{Location: o.values["source"], Fetch: opt.Fetch && !opt.Offline && !opt.Frozen}
	if origin.Location != "" && (tools != nil || model.IsWASI(opt.Target) || opt.Target == model.MSVCTarget) {
		return usageError("--source 仅适用于发行版的原生或交叉编译工具链")
	}
	if tools == nil {
		if operation != "pin" {
			if err := toolchain.RequirePin(source, opt.CacheDir, opt.Target, nil); err != nil {
				return err
			}
		}
		progress := o.toolchainProgress(errOut)
		if operation == "repair" && opt.Target != model.MSVCTarget {
			if err := toolchain.Repair(ctx, opt.CacheDir, opt.Target, origin, progress); err != nil {
				return err
			}
		}
		full := o.values["verify-toolchain"] != "" || operation == "prepare" || operation == "repair" || operation == "pin"
		if operation == "repair" && opt.Target == model.MSVCTarget {
			tools, err = toolchain.RepairMSVC(ctx, opt.CacheDir)
		} else {
			tools, err = toolchain.OpenFrom(ctx, opt.CacheDir, opt.Target, full, origin, progress)
		}
		if err != nil {
			if errors.Is(err, toolchain.ErrUntrusted) {
				return phase("ARTIFACT_UNTRUSTED", err)
			}
			return phase("TOOLCHAIN_MISSING", err)
		}
		defer releaseAfter(&resultErr, tools.Close)
	}
	if operation != "pin" {
		if err := toolchain.RequirePin(source, opt.CacheDir, opt.Target, tools); err != nil {
			return err
		}
	}
	cached := false
	if !o.compilerProbed {
		force := operation == "check" || operation == "repair" || operation == "pin" || o.values["verify-toolchain"] != ""
		cached, err = o.checkCompiler(ctx, opt.CacheDir, tools, profile, force, errOut)
		if err != nil {
			return phase("COMPILER_CHECK_FAILED", err)
		}
	}
	if operation == "pin" {
		pin := tools.Pin()
		if err := writeCompilerPin(ctx, source, opt.Target, &pin); err != nil {
			return err
		}
	}
	delete(o.values, "verify-toolchain") // The probe already checked the requested tree.
	o.checkedCompiler = tools
	result := compilerResult{Compiler: tools.Local, Mode: mode, Project: source, Target: opt.Target, Profile: opt.Profile,
		Operation: operation, Version: tools.Version, CheckCached: cached, CRT: profile.CRT,
		Toolchain: tools.Flavor, ToolchainDigest: tools.ID, CC: tools.CC, CXX: tools.CXX}
	if opt.Target == model.MSVCTarget {
		result.CRT = cmp.Or(profile.CRT, "MT")
	}
	if operation != "configure" {
		if o.values["json"] != "" {
			return writeJSON(out, result)
		}
		if o.values["quiet"] != "" {
			return nil
		}
		return printCompilerResult(out, result)
	}
	if mode == model.BuildSystemCMakeNative {
		result.Mode = "cmake" // Keep the established result spelling.
	}
	if mode == model.BuildSystemCPX || mode == model.BuildSystemCMakeNative {
		if err := buildCommand(ctx, "sync", "ide-only", root, executable, o, opt, nil, io.Discard, errOut); err != nil {
			return err
		}
		driver := tools.WithCompilerDefaults()
		result.CCArgs, result.CXXArgs = driver.CCArgs, driver.CXXArgs
		result.CompileCommands = filepath.Join(root, ".cpx", "ide", "compile_commands.json")
	} else if err := configureExternalCompiler(ctx, o, opt, source, root, executable, cmake, &result, errOut); err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, result)
	}
	return printCompilerResult(out, result)
}

func printCompilerResult(out io.Writer, r compilerResult) error {
	status := "C/C++ 编译和链接检查通过"
	if r.CheckCached {
		status = "复用已通过的 C/C++ 编译和链接检查"
	}
	if r.Operation == "repair" && r.Compiler != nil {
		status += "，未修改本机安装"
	}
	lines := []string{fmt.Sprintf("%s（%s / %s / %s）", status, r.Toolchain, r.Target, r.Profile)}
	if r.Operation == "pin" {
		lines = append(lines, "已固定工具链 "+filepath.Join(r.Project, model.ToolchainFile), "工具链摘要 "+r.ToolchainDigest)
	}
	if r.Operation == "configure" {
		lines = append(lines, "配置方式 "+r.Mode)
	}
	lines = append(lines, "C 编译器 "+r.CC, "C++ 编译器 "+r.CXX)
	for _, item := range []struct{ label, value string }{
		{"工具链版本", r.Version}, {"运行库", r.CRT},
		{"环境", r.Environment}, {"CMake 工具链文件", r.ToolchainFile}, {"CMake 生成器", r.Generator},
		{"CMake 构建目录", r.BuildDir}, {"编译数据库", r.CompileCommands},
	} {
		if item.value != "" {
			lines = append(lines, item.label+" "+item.value)
		}
	}
	_, err := fmt.Fprintln(out, strings.Join(lines, "\n"))
	return err
}

func compilerProject(o options) (projectEntry, error) {
	mode := cmp.Or(o.values["mode"], "auto")
	switch mode {
	case "cmake":
		mode = model.BuildSystemCMakeNative
	case "auto", model.BuildSystemCPX, model.BuildSystemCMakeNative, model.BuildSystemCMakeExternal, "env":
	default:
		return projectEntry{}, usageError("无效的 --mode %q，可选 auto、cpx、cmake-native、cmake-external、env", mode)
	}
	start := o.values["project"]
	entry, err := selectProjectEntry(start, mode)
	if err != nil && !(mode == "auto" && errors.Is(err, errNoProject)) {
		return projectEntry{}, err
	}
	if entry.source != "" {
		return entry, nil
	}
	dir, err := filepath.Abs(cmp.Or(start, "."))
	if err != nil {
		return projectEntry{}, err
	}
	if filepath.Base(start) == "CMakeLists.txt" {
		dir = filepath.Dir(dir)
	}
	return projectEntry{mode: "env", source: dir}, nil
}

func compilerWorkDir(root, target, profile, member string) string {
	dir := filepath.Join(root, ".cpx", "compiler", target, profile)
	if member != "" {
		dir = filepath.Join(dir, "members", member)
	}
	return dir
}

func makeCompilerDirectory(root, directory string) error {
	rel, err := filepath.Rel(root, directory)
	if err != nil || !filepath.IsLocal(rel) {
		return usageError("编译器配置目录 %q 必须位于工程内", directory)
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		root = filepath.Join(root, part)
		if err := os.Mkdir(root, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if exists, err := platform.DirectoryExists(root); err != nil {
			return err
		} else if !exists {
			return fmt.Errorf("WORKSPACE_CHANGED: 编译器配置目录 %s 已被移除", root)
		}
	}
	return nil
}
