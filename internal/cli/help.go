package cli

import (
	"fmt"
	"io"
	"strings"
)

type optionSpec struct {
	short              byte
	value, description string
}

var optionSpecs = map[string]optionSpec{
	"lib":                 {description: "生成静态库工程，省略时生成可执行程序工程"},
	"project":             {value: "PATH", description: "指定工程目录或 cpx.toml 路径"},
	"cache-dir":           {value: "DIR", description: "指定本地缓存目录"},
	"registry-dir":        {value: "PATH", description: "指定离线注册表的目录或归档文件"},
	"target":              {short: 't', value: "TRIPLE", description: "选择目标平台三元组"},
	"profile":             {short: 'p', value: "PROFILE", description: "选择构建配置，例如 debug 或 release"},
	"features":            {value: "NAME[,NAME...]", description: "启用逗号分隔的工作区根特性"},
	"no-default-features": {description: "关闭工作区根的默认特性"},
	"condition":           {value: "KEY=VALUE", description: "设置矩阵条件，可重复指定不同的键"},
	"frozen":              {description: "要求使用匹配的现有锁文件，保持锁文件内容不变"},
	"release":             {description: "使用 release 配置，与 --profile 互斥"},
	"verify-toolchain":    {description: "完整校验发行文件中的工具链载荷"},
	"verbose":             {short: 'v', description: "显示详细构建进度"},
	"quiet":               {short: 'q', description: "隐藏常规构建进度"},
	"package":             {short: 'p', value: "PACKAGE", description: "选择要修改依赖的工作区成员包名"},
	"public":              {description: "将新增依赖公开给该包的使用方"},
	"optional":            {description: "将新增依赖标记为可选"},
	"path":                {value: "DIR", description: "从所选成员的相对路径添加单个依赖"},
	"jobs":                {short: 'j', value: "N", description: "限制并行构建任务数，须为正整数"},
	"lock-only":           {description: "更新工作区锁文件，可配合 --frozen 仅检查"},
	"deps-only":           {description: "准备依赖及其构建产物"},
	"compile-commands":    {description: "为编辑器生成编译数据库"},
	"export":              {value: "DIR", description: "向指定目录导出库、公开头文件和 cpx 安装清单"},
	"explain":             {description: "查看指定包或目标的动作缓存命中和失效原因"},
	"bundle":              {description: "生成可执行程序的分发目录"},
	"fail-fast":           {description: "遇到第一个失败的测试就结束"},
	"cache":               {description: "回收过期的本地缓存对象"},
	"purge-cache":         {description: "清空本地缓存"},
	"dry-run":             {description: "预览 --cache 或 --purge-cache 将清理的内容"},
	"max-age":             {value: "DURATION", description: "为 --cache 指定回收时限，默认 30d"},
}

const diagnosticOption = "--diagnostic-format json"
const diagnosticDescription = "以 JSON 输出错误，可放在命令前后"

func indexHelp(w io.Writer) {
	fmt.Fprintln(w, "cpx  ·  离线 C++ 包管理与构建\n\n用法  cpx <命令> [选项]\n      cpx [全局选项]\n\n命令")
	for _, cmd := range commands {
		fmt.Fprintf(w, "  %-14s %s\n", cmd.name, cmd.description)
	}
	fmt.Fprintln(w, "\n全局选项")
	fmt.Fprintf(w, "  %-31s %s\n", "-h, --help", "显示帮助")
	fmt.Fprintf(w, "  %-31s %s\n", "-V, --version", "显示软件版本和主机目标")
	fmt.Fprintf(w, "  %-31s %s\n", "--licenses", "显示内置组件的第三方许可")
	fmt.Fprintf(w, "  %-31s %s\n", diagnosticOption, diagnosticDescription)
	fmt.Fprintln(w, "\n使用 cpx <命令> --help 查看选项和示例。")
}

func commandHelp(w io.Writer, cmd command) {
	fmt.Fprintf(w, "用法  cpx %s\n\n%s\n", cmd.usage, cmd.description)
	fmt.Fprintln(w, "\n选项")
	for key := range strings.FieldsSeq(cmd.flags) {
		spec := optionSpecs[key]
		label := "--" + key
		if spec.short != 0 {
			label = fmt.Sprintf("-%c, %s", spec.short, label)
		}
		if spec.value != "" {
			label += " <" + spec.value + ">"
		}
		switch {
		case key == "features" && cmd.name == "add":
			spec.description = "为这次添加的每个依赖启用逗号分隔的特性"
		case key == "cache-dir" && cmd.name == "clean":
			spec.description = "指定 --cache 或 --purge-cache 使用的缓存目录"
		}
		fmt.Fprintf(w, "  %-31s %s\n", label, spec.description)
	}
	fmt.Fprintf(w, "  %-31s %s\n", "-h, --help", "显示此命令的帮助")
	fmt.Fprintf(w, "  %-31s %s\n", diagnosticOption, diagnosticDescription)
	if cmd.name == "build" {
		fmt.Fprintln(w, "\n每次只选一种构建模式（--lock-only、--deps-only、--compile-commands、--export、--explain、--bundle）。")
		fmt.Fprintln(w, "--lock-only 只可同时指定 --project、--cache-dir、--registry-dir 和 --frozen。")
		fmt.Fprintln(w, "--explain 需要一个包名或目标作为位置参数，只可附加 --project 和 --cache-dir。")
	}
	fmt.Fprintln(w, "\n示例")
	for line := range strings.SplitSeq(cmd.examples, "\n") {
		fmt.Fprintln(w, "  "+line)
	}
}
