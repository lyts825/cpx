package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"kaede/internal/env"
	"kaede/internal/envshim"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
)

// envCommand 分派环境查询、选择、校验、修复和激活脚本生成。
// 列举与选择默认环境无需事先找到一个已安装的环境。
func envCommand(ctx context.Context, cmd command, args []string, inv Invocation, out, errOut io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		commandHelp(out, cmd, inv.Color, len(args) == 1 && args[0] == "--help")
		return nil
	}
	sub, ok := lookupSubcommand(cmd, args[0])
	if !ok {
		return withHint(usageError("env 未知子命令 %q", args[0]), suggestSubcommand("env", args[0], subcommandNames(cmd)))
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
	if sub.name == "use" {
		return useEnvironment(o, out)
	}
	if sub.name == "hook" && len(o.positional) != 1 || sub.name != "hook" && len(o.positional) != 0 {
		return usageError("用法 kaede %s", sub.usage)
	}
	if sub.name == "list" {
		cache, err := cacheDirectory(o.values["cache-dir"])
		if err != nil {
			return err
		}
		entries, err := env.List(ctx, cache, false)
		if err != nil {
			return err
		}
		if o.values["json"] != "" {
			return writeJSON(out, entries)
		}
		for _, e := range entries {
			if _, err := fmt.Fprintf(out, "%s  %s / %s  %s\n", e.Kind, e.Target, e.Profile, e.Path); err != nil {
				return err
			}
		}
		return nil
	}
	dest, err := locateEnv(&o)
	if err != nil {
		return err
	}
	if sub.name == "check" {
		return checkEnvironment(ctx, dest, o, out)
	}
	if sub.name == "info" {
		// 在环境读取租约内获取同一代的配置和索引信息。过期环境仍可查看，并额外提示如何修复。
		release, err := envshim.ReadLease(dest)
		if err != nil {
			return err
		}
		defer release()
		info, err := env.Inspect(dest, toolchain.BundleDigest())
		if err != nil {
			return err
		}
		if info.Stale && o.showProgress() {
			fmt.Fprintf(errOut, "warning[ENV_STALE]: %v，请运行 kaede env repair --verify\n", info.StaleReasons)
		}
		if o.values["json"] != "" {
			return writeJSON(out, info)
		}
		if info.Generation != "" {
			fmt.Fprintf(out, "名称 %s\n代次 %s\n索引 %s\n", info.Environment, info.Generation, info.IndexFile())
		}
		_, err = fmt.Fprintf(out, "环境 %s\n类型 %s\n目标 %s\n配置 %s\n成员 %s\n布局 %s / %s\n运行库 %s\n组件数 %d\n工具链 %s\n工程 %s\n",
			dest, info.Kind, info.Target, info.Profile, info.Member, info.Layout, info.Isolation, info.CXXRuntime, info.Components, info.ToolchainStatus, info.ProjectStatus)
		return err
	}
	m, err := envshim.LoadMetadata(dest)
	if err != nil {
		if sub.name == "repair" && o.selection != nil && o.values["env"] == "" && strings.HasPrefix(err.Error(), "ENV_NOT_FOUND:") {
			// 整个派生目录丢失时，可从工作区声明重新创建已选择的环境。任意 --env 路径没有这样的依据，
			// 不能据此猜测独立环境配置。
			if o.values["verify"] != "" {
				o.values["verify-toolchain"] = "true"
			}
			return venvCommand(ctx, o, inv.Executable, out, errOut)
		}
		return err
	}
	if sub.name == "hook" {
		if err := envshim.RequireCurrent(dest, m); err != nil {
			return err
		}
		body, err := env.Activation(o.positional[0], dest, m)
		return writeResult(out, body, err)
	}
	// 默认沿用登记的工具链身份。当前发行文件带有不同的工具链时，要求显式选择升级后再重建环境。
	if old, bundled := m.Toolchain.Digest, toolchain.DigestForTarget(m.Target); bundled != "" && old != bundled && o.values["upgrade-toolchain"] == "" {
		return withHint(fmt.Errorf("ENV_TOOLCHAIN_MISSING: 当前发行文件无法复核环境的工具链 %s", old),
			"使用原发行文件修复，或加 --upgrade-toolchain 切换到当前工具链")
	}
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	if o.values["cache-dir"] == "" {
		opt.CacheDir = m.CacheDir()
	}
	if o.values["verify"] != "" {
		o.values["verify-toolchain"] = "true"
	}
	o.values["clear"] = "true"
	if err := refreshEnvironment(ctx, dest, m, opt, o, inv.Executable, errOut); err != nil {
		return err
	}
	return writeEnvResult(ctx, dest, o, out, errOut)
}

// envExecute 为 shell 和 exec 选择执行环境。带 --with 时先准备临时环境，
// 并在子进程退出前持续保护其共享缓存。
func envExecute(ctx context.Context, name string, o options, executable string, out, errOut io.Writer) (resultErr error) {
	if len(o.positional) != 0 || name == "exec" && len(o.forward) == 0 {
		cmd, _ := lookup(name)
		return usageError("用法 kaede %s", cmd.usage)
	}
	var dest string
	var err error
	if len(o.with) != 0 {
		cache, err := cacheDirectory(o.values["cache-dir"])
		if err != nil {
			return err
		}
		ctx, release, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
		if err != nil {
			return err
		}
		defer releaseAfter(&resultErr, release)
		dest, err = ephemeralEnvironment(ctx, o, executable, errOut)
		if err != nil {
			return err
		}
		return launchEnv(ctx, name, dest, o.forward, out, errOut)
	}
	dest, err = locateEnv(&o)
	if err != nil {
		return err
	}
	return launchEnv(ctx, name, dest, o.forward, out, errOut)
}

// launchEnv 持有环境与缓存的读取租约，核对当前代次和安装清单，
// 再以该环境的变量和调用方的标准流启动子进程。
func launchEnv(ctx context.Context, name, dest string, forwarded []string, out, errOut io.Writer) (resultErr error) {
	read, err := envshim.ReadLease(dest)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, read)
	m, err := envshim.LoadMetadata(dest)
	if err != nil {
		return err
	}
	ctx, release, err := platform.LeaseCacheContext(ctx, m.CacheDir(), platform.SharedLease)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, release)
	if err := envshim.RequireCurrent(dest, m); err != nil {
		return err
	}
	if _, err := envshim.LoadInstallation(dest, m); err != nil {
		return err
	}
	var cmd *exec.Cmd
	if name == "shell" {
		tool, args, err := environmentShell(m)
		if err != nil {
			return err
		}
		cmd = exec.CommandContext(ctx, tool, args...)
	} else {
		tool, err := environmentProgram(dest, forwarded[0])
		if err != nil {
			return phase("RUN_FAILED", err)
		}
		cmd, err = newEnvProcess(ctx, tool, forwarded[1:])
		if err != nil {
			return err
		}
	}
	cmd.Env = env.BuildChildEnv(dest, m, os.Environ(), name == "exec")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, out, errOut
	if err := platform.RunCommand(ctx, cmd); err != nil {
		return phase("RUN_FAILED", err)
	}
	return nil
}

// environmentProgram 对未指定目录的程序名优先搜索环境 bin，
// Windows 还会尝试可执行文件和批处理后缀。显式路径或未命中时交给系统查找。
func environmentProgram(root, name string) (string, error) {
	if !strings.ContainsAny(name, "/\\:") {
		candidates := []string{name}
		if ext := strings.ToLower(filepath.Ext(name)); runtime.GOOS == "windows" && ext != ".exe" && ext != ".cmd" && ext != ".bat" {
			candidates = []string{name + ".exe", name + ".cmd", name + ".bat"}
		}
		for _, leaf := range candidates {
			file := filepath.Join(root, "bin", leaf)
			if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() {
				return file, nil
			}
		}
	}
	return exec.LookPath(name)
}

// environmentShell 优先采用 KAEDE_SHELL，未指定时逐个尝试平台默认程序。
// 为 PowerShell 构造提示符时转义环境名称中的单引号。
func environmentShell(m envshim.Metadata) (string, []string, error) {
	var candidates []string
	if shell := os.Getenv("KAEDE_SHELL"); shell != "" {
		candidates = []string{shell}
	} else if runtime.GOOS == "windows" {
		candidates = []string{"pwsh", "powershell", os.Getenv("COMSPEC"), "cmd.exe"}
	} else {
		candidates = []string{os.Getenv("SHELL"), "/bin/sh"}
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		tool, err := exec.LookPath(candidate)
		if err != nil {
			continue
		}
		switch strings.TrimSuffix(strings.ToLower(filepath.Base(tool)), ".exe") {
		case "powershell", "pwsh":
			prefix := strings.ReplaceAll("(cpx:"+m.Prompt+") ", "'", "''")
			return tool, []string{"-NoLogo", "-NoExit", "-Command", "if (-not $env:KAEDE_ENV_DISABLE_PROMPT) { $global:_CPX_ORIGINAL_PROMPT = (Get-Item Function:prompt).ScriptBlock; function global:prompt { '" + prefix + "' + (& $global:_CPX_ORIGINAL_PROMPT) } }"}, nil
		case "cmd":
			return tool, []string{"/D"}, nil
		}
		return tool, nil, nil
	}
	return "", nil, phase("RUN_FAILED", errors.New("未找到可启动的 Shell"))
}
