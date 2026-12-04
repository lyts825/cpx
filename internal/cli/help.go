package cli

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

type optionSpec struct {
	short              byte
	value, description string
}

var optionSpecs = map[string]optionSpec{
	"lib":                 {description: "生成静态库工程"},
	"bin":                 {description: "默认生成可执行程序工程"},
	"project":             {value: "PATH", description: "指定工程目录或 cpx.toml 路径"},
	"cache-dir":           {value: "DIR", description: "指定本地缓存目录"},
	"registry-dir":        {value: "PATH", description: "指定离线注册表的目录或归档文件"},
	"target":              {short: 't', value: "TRIPLE", description: "选择目标平台三元组"},
	"profile":             {short: 'p', value: "PROFILE", description: "选择构建配置，例如 debug 或 release"},
	"features":            {value: "NAME[,NAME...]", description: "启用逗号分隔的工作区根特性"},
	"no-default-features": {description: "关闭工作区根的默认特性"},
	"condition":           {value: "KEY=VALUE", description: "设置矩阵条件，可重复指定不同的键"},
	"frozen":              {description: "要求使用匹配的现有锁文件，保持锁文件内容不变"},
	"offline":             {description: "默认离线"},
	"release":             {description: "使用 release 配置，与 --profile 互斥"},
	"verify-toolchain":    {description: "完整校验发行文件中的工具链载荷"},
	"verbose":             {short: 'v', description: "显示详细构建进度"},
	"quiet":               {short: 'q', description: "隐藏常规构建进度"},
	"package":             {short: 'p', value: "PACKAGE", description: "选择要修改依赖的工作区成员包名"},
	"public":              {description: "将新增依赖公开给该包的使用方"},
	"optional":            {description: "将新增依赖标记为可选"},
	"path":                {value: "DIR", description: "从所选成员的相对路径添加单个依赖"},
	"jobs":                {short: 'j', value: "N", description: "限制并行构建任务数，须为正整数"},
	"name":                {value: "TARGET", description: "同位置目标，可用包名/目标名"},
	"bundle":              {description: "生成可执行程序的分发目录"},
	"fail-fast":           {description: "遇到第一个失败的测试就结束"},
	"output":              {value: "DIR", description: "指定原生导出目录"},
	"dry-run":             {description: "预览将回收的对象"},
	"max-age":             {value: "DURATION", description: "回收超过指定时长的对象，默认 30d"},
	"purge-cache":         {description: "清空本地缓存，与 --max-age 互斥"},
}

const diagnosticOption = "--diagnostic-format <json>"
const diagnosticDescription = "以 JSON 输出错误，可放在命令前后"

func indexHelp(w io.Writer, full bool) {
	fmt.Fprintln(w, "cpx  ·  离线 C++ 包管理与构建\n\n用法  cpx <命令> [选项]")
	if !full {
		fmt.Fprintln(w, "\n常用命令")
		for _, name := range []string{"new", "add", "remove", "tree", "build", "run", "test", "clean"} {
			if cmd, ok := lookup(name); ok {
				writeCommandSummary(w, cmd)
			}
		}
		fmt.Fprintln(w, "\n使用 cpx help 查看全部命令，使用 cpx help <命令> 查看选项和示例。")
		return
	}
	for _, group := range commandGroups {
		fmt.Fprintf(w, "\n%s\n", group.title)
		for _, c := range group.commands {
			writeCommandSummary(w, c)
		}
	}
	fmt.Fprintln(w, "\n全局选项")
	fmt.Fprintf(w, "  %-31s %s\n", "-h, --help", "显示帮助")
	fmt.Fprintf(w, "  %-31s %s\n", "-V, --version", "显示软件版本和主机目标")
	fmt.Fprintf(w, "  %-31s %s\n", diagnosticOption, diagnosticDescription)
	fmt.Fprintln(w, "\n使用 cpx help <命令> 或 cpx <命令> --help 查看选项和示例。")
}

func writeCommandSummary(w io.Writer, cmd command) {
	label := cmd.name
	if cmd.alias != "" {
		label += " (" + cmd.alias + ")"
	}
	fmt.Fprintf(w, "  %-14s %s\n", label, cmd.description)
}

func commandHelp(w io.Writer, cmd command) {
	fmt.Fprintf(w, "用法  cpx %s\n\n%s\n", cmd.usage, cmd.description)
	if cmd.alias != "" {
		fmt.Fprintf(w, "命令简写  cpx %s\n", cmd.alias)
	}
	fmt.Fprintln(w, "\n选项")
	flags := strings.Fields(cmd.flags)
	var notes []string
	for _, key := range flags {
		spec := optionSpecs[key]
		label := "--" + key
		if spec.short != 0 && shortOptionKey(cmd, spec.short) == key {
			label = fmt.Sprintf("-%c, %s", spec.short, label)
		}
		if spec.value != "" {
			label += " <" + spec.value + ">"
		}
		switch {
		case key == "frozen":
			label += ", --locked"
		case key == "features" && cmd.name == "add":
			spec.description = "为这次添加的每个依赖启用逗号分隔的特性"
		case key == "profile" && !slices.Contains(flags, "release"):
			notes = append(notes, label+"（仅兼容旧参数）")
			continue
		case key == "offline" || key == "name" || key == "bin":
			notes = append(notes, label+"（"+spec.description+"）")
			continue
		}
		fmt.Fprintf(w, "  %-31s %s\n", label, spec.description)
	}
	fmt.Fprintf(w, "  %-31s %s\n", "-h, --help", "显示此命令的帮助")
	fmt.Fprintf(w, "  %-31s %s\n", diagnosticOption, diagnosticDescription)
	fmt.Fprintln(w, "\n示例")
	for line := range strings.SplitSeq(cmd.examples, "\n") {
		fmt.Fprintln(w, "  "+line)
	}
	if len(notes) != 0 {
		fmt.Fprintln(w, "\n其他选项  "+strings.Join(notes, "  "))
	}
}
