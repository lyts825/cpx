package cli

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"cpx/internal/model"
)

type command struct {
	name, alias, usage, description string
	flags, examples                 string
}

const projectFlags = "project cache-dir registry-dir target"
const matrixFlags = " features no-default-features condition"
const graphFlags = projectFlags + matrixFlags + " frozen offline"
const buildFlags = graphFlags + " profile release verify-toolchain verbose quiet"

// Each command declares its options in help order. The first option with a
// given short spelling wins, so add and remove put package before profile.
var commandGroups = []struct {
	title    string
	commands []command
}{
	{"工程", []command{
		{"new", "", "new [目录] [--lib | --bin]", "在当前目录或新目录创建带测试目标的 C++20 工程", "lib bin", "cpx new hello\ncpx new --lib"},
		{"init", "", "init [目录] [--lib | --bin]", "在已有目录初始化工程", "lib bin", "cpx init . --lib"},
	}},
	{"依赖", []command{
		{"add", "", "add <[注册表/]包名[@约束]>... [选项]\n      cpx add [包名[@约束]] --path <目录> [选项]", "添加直接依赖并更新工作区锁文件", projectFlags + " package profile public optional features path offline", "cpx add curated/fmt curated/zlib --registry-dir ./offline-registry\ncpx add util --path ../util -p app"},
		{"remove", "rm", "remove <包名>... [选项]", "移除直接依赖并更新工作区锁文件", projectFlags + " package profile offline", "cpx remove fmt zlib -p app"},
		{"resolve", "", "resolve [选项]", "生成或检查工作区目标矩阵的锁文件", graphFlags + " profile", "cpx resolve\ncpx resolve --frozen"},
		{"install", "", "install [选项]", "准备已解析的依赖及其构建产物", buildFlags + " jobs", "cpx install --frozen"},
		{"tree", "", "tree [包名] [选项]", "显示依赖树或指定包的引入路径", graphFlags, "cpx tree --frozen\ncpx tree fmt --frozen"},
		{"why", "", "why <包名> [选项]", "解释依赖路径、版本要求与启用的特性", graphFlags + " profile", "cpx why fmt --frozen"},
	}},
	{"开发与交付", []command{
		{"build", "b", "build [目标] [选项]", "编译原生目标，可生成应用分发目录", buildFlags + " name bundle jobs", "cpx build app --release --bundle"},
		{"test", "t", "test [目标] [选项] [-- 参数...]", "运行选中的测试并汇总结果", buildFlags + " name jobs fail-fast", "cpx test app-test --frozen"},
		{"run", "r", "run [目标] [选项] [-- 参数...]", "构建并运行一个可执行目标", buildFlags + " name jobs", "cpx run app -- --help"},
		{"sync", "", "sync [选项]", "生成 IDE 编译数据库", buildFlags, "cpx sync --frozen"},
		{"export", "", "export [目标] [选项]", "导出库、公开头文件和 cpx 安装清单", buildFlags + " name jobs output", "cpx export lib --output ../sdk"},
	}},
	{"维护", []command{
		{"clean", "", "clean [--project <PATH>]", "清理项目的构建视图、工作目录和 IDE 输出", "project", "cpx clean"},
		{"gc", "", "gc [选项]", "回收过期对象或清空本地缓存", "project cache-dir dry-run max-age purge-cache", "cpx gc --dry-run --max-age 30d"},
		{"abi-explain", "", "abi-explain <包或目标> [选项]", "查看动作缓存的命中和失效原因", "project cache-dir", "cpx abi-explain app"},
	}},
	{"信息", []command{
		{"version", "", "version", "显示软件版本和主机目标", "", "cpx version"},
		{"licenses", "", "licenses", "显示管理器内置组件的第三方许可", "", "cpx licenses"},
	}},
}

type options struct {
	values     map[string]string
	features   []string
	conditions map[string]string
	positional []string
	forward    []string
	jobs       int
	help       bool
	structured bool
}

// Invocation keeps global diagnostics separate from arguments forwarded to a child.
type Invocation struct {
	Args []string
	JSON bool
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
		declared := k
		if k == "locked" {
			declared = "frozen"
		}
		if !slices.Contains(allowed, declared) {
			return o, usageError("%s 不支持选项 --%s", cmd.name, k)
		}
		if _, exists := o.values[k]; exists && k != "condition" {
			return o, usageError("选项 --%s 重复", k)
		}
		if optionSpecs[declared].value == "" {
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
	if o.values["release"] != "" {
		if o.values["profile"] != "" {
			return o, usageError("--release 和 --profile 只能选择一个")
		}
		o.values["profile"] = "release"
	}
	if o.values["frozen"] != "" {
		o.values["locked"] = "true"
	}
	if err := model.ValidateMatrixConditions(o.conditions); err != nil {
		return o, usageError("矩阵条件无效，%v", err)
	}
	return o, nil
}

func lookup(name string) (command, bool) {
	for _, group := range commandGroups {
		for _, cmd := range group.commands {
			if cmd.name == name || cmd.alias != "" && cmd.alias == name {
				return cmd, true
			}
		}
	}
	return command{}, false
}
