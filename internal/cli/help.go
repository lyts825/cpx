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
	"c":                   {description: "生成使用 C 源文件的工程"},
	"shared":              {description: "生成共享库工程"},
	"header-only":         {description: "生成纯头文件库工程"},
	"workspace":           {description: "生成包含示例成员包的工作区"},
	"edition":             {value: "STANDARD", description: "选择语言标准，例如 c++17 或 c++20；--c 工程可选 c11、c17 等"},
	"project":             {value: "PATH", description: "指定工程目录或 cpx.toml 路径"},
	"cache-dir":           {value: "DIR", description: "指定本地缓存目录"},
	"registry-dir":        {value: "PATH", description: "指定离线注册表的目录或归档文件"},
	"target":              {short: 't', value: "TRIPLE", description: "选择目标平台三元组"},
	"profile":             {short: 'p', value: "PROFILE", description: "选择构建配置，例如 debug 或 release"},
	"features":            {value: "NAME[,NAME...]", description: "启用逗号分隔的工作区根特性"},
	"all-features":        {description: "启用所选工作区根包声明的全部特性，可配合 --no-default-features。未登记的组合仅用于本次命令"},
	"no-default-features": {description: "关闭工作区根的默认特性"},
	"condition":           {value: "KEY=VALUE", description: "设置矩阵条件，可重复指定不同的键"},
	"frozen":              {description: "要求使用匹配的现有锁文件，保持锁文件内容不变。单独指定时禁止网络访问"},
	"fetch":               {description: "补齐缺失的缓存对象。与 --frozen 同用时只按锁文件的摘要获取对象，且不刷新索引"},
	"release":             {description: "使用 release 配置，与 --profile 互斥"},
	"verify-toolchain":    {description: "完整校验发行文件中的工具链载荷"},
	"allow-native-tools":  {description: "允许经过隔离校验的工作区原生生成器运行"},
	"verbose":             {short: 'v', description: "显示详细构建进度"},
	"quiet":               {short: 'q', description: "隐藏常规构建和下载进度"},
	"package":             {short: 'p', value: "PACKAGE", description: "选择要修改依赖的工作区成员包名"},
	"workspace-package":   {value: "PACKAGE", description: "只选择指定工作区成员的目标"},
	"dev":                 {description: "将依赖添加到所选包的测试依赖中"},
	"update":              {description: "允许更新已有依赖的约束或特性"},
	"public":              {description: "将新增依赖公开给该包的使用方"},
	"optional":            {description: "将新增依赖标记为可选"},
	"path":                {value: "DIR", description: "从所选成员的相对路径添加单个依赖"},
	"jobs":                {short: 'j', value: "N", description: "限制并行任务数，须为正整数"},
	"lock-only":           {description: "更新工作区锁文件，可配合 --frozen 仅检查"},
	"upgrade":             {description: "配合 --lock-only，根据当前注册表索引升级所有包"},
	"upgrade-pkg":         {value: "PACKAGE", description: "配合 --lock-only，只升级指定包"},
	"deps-only":           {description: "准备依赖及其构建产物"},
	"compile-commands":    {description: "为编辑器生成编译数据库"},
	"export":              {value: "DIR", description: "向指定目录导出库、公开头文件和 cpx 安装清单"},
	"cmake":               {description: "随 --export 安装供外部 CMake 工程使用的 cpxConfig.cmake"},
	"export-offline":      {value: "PATH", description: "按现有锁文件导出可离线重放的注册表目录或 ZIP"},
	"pack-port":           {value: "DIR", description: "校验配方、源码或预编译产物，生成静态稀疏注册表"},
	"registry-name":       {value: "NAME", description: "设定稀疏注册表名称。已有目录沿用原名，新目录默认为 local"},
	"artifacts-dir":       {value: "DIR", description: "指定本地预编译归档目录，归档以摘要命名"},
	"sign-key":            {value: "PEM", description: "用 PKCS#8 PEM 格式的 Ed25519 私钥签名注册表"},
	"explain":             {description: "查看指定包或目标的动作缓存命中和失效原因"},
	"bundle":              {description: "生成可执行程序的分发目录"},
	"sbom":                {description: "在 --bundle 或 --export 交付物中生成 SPDX 2.3 JSON 软件物料清单"},
	"json":                {description: "将结构化结果以 JSON 写入标准输出，隐藏下载进度"},
	"registry":            {description: "查询可用注册表及其包、版本、修订、特性和支持平台"},
	"verify":              {description: "校验当前索引、历史快照、配方及其引用的离线源码"},
	"publish":             {value: "REGISTRY", description: "将配方和源码发布到本地注册表目录"},
	"recipe":              {value: "DIR", description: "指定包含 port.toml 的配方目录"},
	"source":              {value: "PATH", description: "指定本地源码目录或上游归档。source.kind = files 要求目录"},
	"fail-fast":           {description: "测试失败后停止调度新测试"},
	"no-run":              {description: "仅构建所选测试目标"},
	"timeout":             {value: "DURATION", description: "每个测试进程的最长运行时间，例如 30s 或 5m"},
	"dist":                {description: "只清理当前工程的 .cpx/dist 分发目录"},
	"cache":               {description: "回收过期的本地缓存对象"},
	"purge-cache":         {description: "清空本地缓存"},
	"dry-run":             {description: "预览 --cache 或 --purge-cache 将清理的内容"},
	"max-age":             {value: "DURATION", description: "为 --cache 指定回收时限，默认 30d"},
}

const diagnosticOption = "--diagnostic-format json"
const diagnosticDescription = "以 JSON 输出错误，可放在命令前后"

func indexHelp(w io.Writer) {
	fmt.Fprintln(w, "cpx  ·  C/C++ 包管理与离线构建\n\n用法  cpx <命令> [选项]\n      cpx [全局选项]\n\n命令")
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
		case key == "dev" && cmd.name == "remove":
			spec.description = "从所选包的测试依赖中移除"
		case key == "fetch" && (cmd.name == "add" || cmd.name == "remove"):
			spec.description = "补齐缺失的缓存对象。配置在线注册表后默认启用"
		case key == "cache-dir" && cmd.name == "clean":
			spec.description = "指定 --cache 或 --purge-cache 使用的缓存目录"
		}
		fmt.Fprintf(w, "  %-31s %s\n", label, spec.description)
	}
	fmt.Fprintf(w, "  %-31s %s\n", "-h, --help", "显示此命令的帮助")
	fmt.Fprintf(w, "  %-31s %s\n", diagnosticOption, diagnosticDescription)
	if cmd.name == "build" || cmd.name == "test" {
		fmt.Fprintln(w, "\n在多包工作区可用 '包名/*' 选择该成员的所有适用目标。例如 cpx "+cmd.name+" 'app/*'。")
	}
	if cmd.name == "build" {
		fmt.Fprintln(w, "\n每次只选一种构建模式（--lock-only、--deps-only、--compile-commands、--export、--export-offline、--explain、--bundle、--pack-port）。")
		fmt.Fprintln(w, "--lock-only 只可同时指定工程、缓存、注册表、--fetch、输出选项及一种锁策略（--frozen、--upgrade、--upgrade-pkg）。")
		fmt.Fprintln(w, "--export-offline 使用现有锁文件的全部解，接受 --frozen、--fetch、工程、缓存、注册表及输出选项。")
		fmt.Fprintln(w, "--pack-port 使用本地的 --source 或 --artifacts-dir。用 --registry-dir 或 CPX_REGISTRY_DIR 选择输出目录。")
		fmt.Fprintln(w, "--explain 需要一个包名或目标作为位置参数，可用 --target、--profile 或 --release 筛选记录。")
	}
	if cmd.name == "tree" {
		fmt.Fprintln(w, "\n--publish 和 --verify 都需搭配 --registry，两者互斥。")
		fmt.Fprintln(w, "--publish 需要 --recipe 和 --source，写入本地注册表目录。--verify 可读取目录或 ZIP。")
		fmt.Fprintln(w, "发布或校验时用 --registry-dir 或 CPX_REGISTRY_DIR 指定位置，省略包名和 --cache-dir。")
		fmt.Fprintln(w, "查询时可用 --project 选取工程配置。--registry --frozen 仅查询本地目录或缓存，且不接受 --fetch。")
	}
	if cmd.name == "add" || cmd.name == "remove" {
		fmt.Fprintln(w, "\n此命令需要更新锁文件。可用 cpx build --lock-only --frozen --fetch 按现有锁文件补齐缓存。")
	}
	if strings.Contains(cmd.flags, "fetch") {
		fmt.Fprintln(w, "\n配置在线注册表时默认联网获取缺失对象。仅使用本地注册表时无需网络。")
	}
	fmt.Fprintln(w, "\n示例")
	for line := range strings.SplitSeq(cmd.examples, "\n") {
		fmt.Fprintln(w, "  "+line)
	}
}
