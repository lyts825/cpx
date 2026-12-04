package cli

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"cpx/internal/exportmeta"
	"cpx/internal/model"
)

type command struct {
	name, usage, description string
	flags                    string
}

const projectFlags = "project cache-dir registry-dir target profile offline"
const matrixFlags = " features no-default-features condition"
const buildFlags = projectFlags + matrixFlags + " locked verify-toolchain verbose quiet"

// Each command opts in to the options it actually implements.
var commands = []command{
	{"new", "new <目录> [--lib | --bin]", "创建带测试目标的 C++20 工程", "lib bin"},
	{"init", "init [目录] [--lib | --bin]", "在已有目录初始化工程", "lib bin"},
	{"resolve", "resolve", "为工作区声明的目标矩阵生成锁文件", projectFlags + matrixFlags + " locked"},
	{"add", "add [注册表/]包名[@约束]", "给工作区成员添加依赖并更新锁文件", projectFlags + " package public optional features path"},
	{"remove", "remove <包名> [--package 成员]", "移除直接依赖并更新整个工作区的锁文件", projectFlags + " package"},
	{"clean", "clean [--project 目录]", "清理项目的构建视图、工作目录和 IDE 输出", "project"},
	{"install", "install", "准备已解析的依赖及其构建产物", buildFlags + " jobs"},
	{"build", "build [--name 目标] [--bundle]", "编译原生目标，可生成应用分发目录", buildFlags + " name bundle jobs"},
	{"test", "test [--name 目标] [--fail-fast] [-- 参数...]", "运行选中的测试并汇总结果", buildFlags + " name jobs fail-fast"},
	{"run", "run [目标] [-- 参数...]", "构建并运行一个可执行目标", buildFlags + " name jobs"},
	{"sync", "sync", "生成 IDE 编译数据库", buildFlags},
	{"export", "export [--format cmake,cps,pkgconfig] [--output 目录]", "导出可搬移的库、公开头文件及消费端元数据", buildFlags + " name jobs format output"},
	{"why", "why <包名>", "解释依赖路径、版本要求与启用的特性", projectFlags + matrixFlags + " locked"},
	{"abi-explain", "abi-explain <包或目标>", "查看动作缓存的命中和失效原因", "project cache-dir"},
	{"gc", "gc [--dry-run] [--max-age 30d | --purge-cache]", "回收过期对象，或清空指定的本地缓存", "project cache-dir dry-run max-age purge-cache"},
	{"version", "version", "显示软件版本和主机目标", ""},
	{"licenses", "licenses", "显示管理器内置组件的第三方许可", ""},
}

type options struct {
	values     map[string]string
	features   []string
	formats    []exportmeta.Format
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

func shortOption(cmd, arg string) string {
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return arg
	}
	var key string
	switch arg[1] {
	case 'v', 'q':
		if len(arg) != 2 {
			return arg
		}
		if arg == "-v" {
			return "--verbose"
		}
		return "--quiet"
	case 'j':
		key = "jobs"
	case 'p':
		key = "profile"
		if cmd == "add" || cmd == "remove" {
			key = "package"
		}
	case 't':
		key = "target"
	default:
		return arg
	}
	if len(arg) > 2 {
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
		a = shortOption(cmd.name, a)
		if !strings.HasPrefix(a, "--") {
			return o, usageError("未知选项 %s", a)
		}
		k, v, assigned := strings.Cut(a[2:], "=")
		if !slices.Contains(allowed, k) {
			return o, usageError("%s 不支持选项 --%s", cmd.name, k)
		}
		if _, exists := o.values[k]; exists && k != "condition" {
			return o, usageError("选项 --%s 重复", k)
		}
		switch k {
		case "lib", "bin", "locked", "offline", "bundle", "dry-run", "purge-cache", "verify-toolchain", "no-default-features", "public", "optional", "verbose", "quiet", "fail-fast":
			if assigned {
				return o, usageError("--%s 是无值开关", k)
			}
			v = "true"
		default:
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
	if cmd.name == "export" {
		formats, err := exportmeta.ParseFormats(o.values["format"])
		if err != nil {
			return o, usageError("--format 参数有误，%v", err)
		}
		o.formats = formats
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

func help(w io.Writer, cmd *command) {
	if cmd != nil {
		fmt.Fprintf(w, "cpx %s\n%s\n", cmd.usage, cmd.description)
		if cmd.flags != "" {
			fmt.Fprint(w, "选项")
			for _, k := range strings.Fields(cmd.flags) {
				switch k {
				case "jobs":
					fmt.Fprint(w, "  -j/--jobs <N>")
				case "target":
					fmt.Fprint(w, "  -t/--target")
				case "profile":
					if cmd.name == "add" || cmd.name == "remove" {
						fmt.Fprint(w, "  --profile")
					} else {
						fmt.Fprint(w, "  -p/--profile")
					}
				case "package":
					fmt.Fprint(w, "  -p/--package")
				case "verbose":
					fmt.Fprint(w, "  -v/--verbose")
				case "quiet":
					fmt.Fprint(w, "  -q/--quiet")
				default:
					fmt.Fprintf(w, "  --%s", k)
				}
			}
			fmt.Fprintln(w)
		}
		return
	}
	fmt.Fprintln(w, "cpx  ·  离线 C++ 包管理与构建\n\n用法  cpx <命令> [选项]")
	for _, c := range commands {
		fmt.Fprintf(w, "  %-13s %s\n", c.name, c.description)
	}
	fmt.Fprintln(w, "\n使用 cpx help <命令> 查看用法。可在命令前后加 --diagnostic-format=json 读取 JSON 错误。")
}
