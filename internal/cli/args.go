package cli

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"cpx/internal/model"
)

type command struct {
	name, usage, description string
	flags, examples          string
}

const projectFlags = "project cache-dir registry-dir target"
const matrixFlags = " features all-features no-default-features condition"
const graphFlags = projectFlags + matrixFlags + " frozen fetch quiet workspace-package"
const buildFlags = graphFlags + " profile release verify-toolchain verbose jobs allow-native-tools"

// Each command declares its options in help order.
var commands = []command{
	{"new", "new [目录] [选项]", "在当前目录或新目录创建带测试目标的 C 或 C++ 工程", "lib c shared header-only workspace edition", "cpx new hello\ncpx new --lib\ncpx new math --c --shared"},
	{"add", "add <[注册表/]包名[@约束]>... [选项]\n      cpx add [包名[@约束]] --path <目录> [选项]", "添加或更新直接依赖并更新工作区锁文件", projectFlags + " package public optional features path dev update fetch quiet json", "cpx add curated/fmt curated/zlib --registry-dir ./offline-registry\ncpx add util --path ../util -p app"},
	{"remove", "remove <包名>... [选项]", "移除直接依赖并更新工作区锁文件", projectFlags + " package dev fetch quiet json", "cpx remove fmt zlib -p app"},
	{"tree", "tree [包名] [选项]\n      cpx tree --registry [[注册表/]包名] [选项]", "显示依赖树、包的引入路径或注册表目录", graphFlags + " json registry verify publish recipe source", "cpx tree --frozen\ncpx tree fmt --frozen\ncpx tree --registry curated/fmt --json\ncpx tree --registry --registry-dir ./offline-registry\ncpx tree --registry --publish local --recipe ./recipe --source ./source --registry-dir ./mirror\ncpx tree --registry --verify --registry-dir ./mirror"},
	{"build", "build [目标] [选项]", "构建目标、生成锁文件和准备交付产物", buildFlags + " lock-only upgrade upgrade-pkg deps-only compile-commands export cmake export-offline explain bundle sbom json pack-port source registry-name artifacts-dir sign-key", "cpx build app --release --bundle\ncpx build lib --export ../sdk\ncpx build --lock-only\ncpx build --lock-only --upgrade-pkg fmt\ncpx build --lock-only --frozen --fetch\ncpx build --export-offline ./offline.zip\ncpx build --pack-port ./recipe --source ./upstream.tar.gz --registry-dir ./registry\ncpx build app --explain"},
	{"run", "run [目标] [选项] [-- 参数...]", "构建并运行一个可执行目标", buildFlags, "cpx run app -- --help"},
	{"test", "test [目标] [选项] [-- 参数...]", "构建并运行选中的测试，按目标汇总结果", buildFlags + " fail-fast no-run timeout json", "cpx test app-test --frozen\ncpx test --jobs 4 --timeout 30s --json"},
	{"clean", "clean [--project <PATH>] [--dist]\n      cpx clean --cache [选项]\n      cpx clean --purge-cache [选项]", "清理项目构建产物、分发目录或本地缓存", "project dist cache purge-cache cache-dir dry-run max-age", "cpx clean\ncpx clean --dist\ncpx clean --cache --dry-run --max-age 30d"},
}

type options struct {
	values     map[string]string
	features   []string
	conditions map[string]string
	positional []string
	forward    []string
	jobs       int
	timeout    time.Duration
	help       bool
	structured bool
}

// Invocation keeps global diagnostics separate from arguments forwarded to a child.
type Invocation struct {
	Args       []string
	JSON       bool
	Executable string
}

func ParseInvocation(args []string) (Invocation, error) {
	inv := Invocation{Args: make([]string, 0, len(args))}
	var problem error
	seen := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			inv.Args = append(inv.Args, args[i:]...)
			break
		}
		key, value, assigned := strings.Cut(a, "=")
		if key != "--diagnostic-format" {
			inv.Args = append(inv.Args, a)
			continue
		}
		if !assigned && i+1 < len(args) && args[i+1] == "json" {
			i++
			value = args[i]
		}
		if value != "json" {
			problem = usageError("--diagnostic-format 需要参数 json")
		} else {
			inv.JSON = true
		}
		if seen {
			problem = usageError("选项 --diagnostic-format 重复")
		}
		seen = true
	}
	return inv, problem
}

func shortOptionKey(cmd command, short byte) string {
	for key := range strings.FieldsSeq(cmd.flags) {
		if optionSpecs[key].short == short {
			return key
		}
	}
	return ""
}

func shortOption(cmd command, arg string) string {
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return arg
	}
	key := shortOptionKey(cmd, arg[1])
	if key == "" {
		return arg
	}
	if len(arg) > 2 {
		if optionSpecs[key].value == "" {
			return arg
		}
		return "--" + key + "=" + strings.TrimPrefix(arg[2:], "=")
	}
	return "--" + key
}

func usageError(format string, args ...any) error {
	return fmt.Errorf("USAGE: "+format, args...)
}

func parse(cmd command, args []string) (options, error) {
	o := options{values: make(map[string]string)}
	allowed := strings.Fields(cmd.flags)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if cmd.name != "run" && cmd.name != "test" {
				return o, usageError("%s 不接受程序参数", cmd.name)
			}
			o.forward = args[i+1:]
			break
		}
		if a == "--help" || a == "-h" {
			o.help = true
			continue
		}
		if !strings.HasPrefix(a, "-") {
			o.positional = append(o.positional, a)
			continue
		}
		a = shortOption(cmd, a)
		if !strings.HasPrefix(a, "--") {
			return o, usageError("未知选项 %s", a)
		}
		k, v, assigned := strings.Cut(a[2:], "=")
		if !slices.Contains(allowed, k) {
			if k == "frozen" && (cmd.name == "add" || cmd.name == "remove") {
				return o, usageError("%s 不支持选项 --frozen。可用 cpx build --lock-only --frozen --fetch 按现有锁文件补齐缓存", cmd.name)
			}
			return o, usageError("%s 不支持选项 --%s", cmd.name, k)
		}
		if _, exists := o.values[k]; exists && k != "condition" {
			return o, usageError("选项 --%s 重复", k)
		}
		if optionSpecs[k].value == "" {
			if assigned {
				return o, usageError("--%s 是无值开关", k)
			}
			v = "true"
		} else {
			if !assigned {
				i++
				if i == len(args) || strings.HasPrefix(args[i], "-") {
					return o, usageError("--%s 需要参数", k)
				}
				v = args[i]
			}
			if v == "" {
				return o, usageError("--%s 需要非空参数", k)
			}
		}
		switch k {
		case "timeout":
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				return o, usageError("--timeout 需要正时长，例如 30s 或 5m")
			}
			o.timeout = d
		case "workspace-package", "upgrade-pkg", "registry-name":
			if !model.ValidName(v) {
				return o, usageError("--%s 需要有效的包名", k)
			}
		case "jobs":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return o, usageError("--jobs 需要正整数，收到 %q", v)
			}
			o.jobs = n
		case "features":
			for _, item := range strings.Split(v, ",") {
				f := strings.TrimSpace(item)
				if !model.ValidName(f) || slices.Contains(o.features, f) {
					return o, usageError("无效或重复的特性名 %q", f)
				}
				o.features = append(o.features, f)
			}
		case "condition":
			key, value, ok := strings.Cut(v, "=")
			if !ok {
				return o, usageError("--condition 需要一个清单可声明的 键=值，收到 %q", v)
			}
			if o.conditions == nil {
				o.conditions = make(map[string]string)
			}
			if _, exists := o.conditions[key]; exists {
				return o, usageError("条件 %q 重复", key)
			}
			o.conditions[key] = value
		}
		o.values[k] = v
	}
	if o.values["quiet"] != "" && o.values["verbose"] != "" {
		return o, usageError("--quiet 和 --verbose 只能选择一个")
	}
	if o.values["no-run"] != "" && (o.timeout > 0 || o.values["fail-fast"] != "" || len(o.forward) > 0) {
		return o, usageError("--no-run 只构建测试目标，不能同时指定 --timeout、--fail-fast 或测试程序参数")
	}
	if o.values["release"] != "" {
		if o.values["profile"] != "" {
			return o, usageError("--release 和 --profile 只能选择一个")
		}
		o.values["profile"] = "release"
	}
	if err := model.ValidateMatrixConditions(o.conditions); err != nil {
		return o, usageError("矩阵条件无效，%v", err)
	}
	return o, nil
}

func lookup(name string) (command, bool) {
	for _, cmd := range commands {
		if cmd.name == name {
			return cmd, true
		}
	}
	return command{}, false
}
