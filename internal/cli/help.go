// help.go 定义命令行选项的共享规格表以及总览/命令级帮助文本渲染逻辑，
// 供参数解析、帮助输出与 shell 补全脚本共用同一份声明。
//
// help.go defines the shared CLI option specification table and the rendering logic
// for index and per-command help pages, keeping argument parsing, help output, and
// shell completion scripts driven by a single source of truth.

package cli

import (
	"fmt"
	"io"
	"strings"
)

// optionSpec 同时描述短选项、取值占位符和默认说明。短名称为零表示没有别名，
// 空占位符表示通常无需取值。
// optionSpec describes a flag's short alias, value placeholder, and default help text.
// A zero short byte means there is no short alias, and an empty value normally means the flag takes no argument.
type optionSpec struct {
	short       byte   // 单字符短选项名，0 表示没有短选项别名。 / Single-character short flag name; 0 means no short alias.
	value       string // 取值占位符（非空通常表示需要参数值，特例见 optionTakesValue）。 / Value placeholder (non-empty usually means a value is required; see optionTakesValue for exceptions).
	description string // 帮助页与补全脚本共用的默认说明文本。 / Default description shared by help pages and shell completion scripts.
}

// optionSpecs 以不含连字符的长名称为键，为解析、帮助和补全提供统一规格。
// 每个命令支持的子集与显示顺序由 commands 规定。
// optionSpecs maps each long option name (without leading dashes) to its unified specification
// for parsing, help rendering, and completions. The subset and display order per command live in commands.
var optionSpecs = map[string]optionSpec{
	"compiler":            {value: "SELECTOR", description: "本次选择 auto、gcc、clang、clang-msvc、msvc、候选编号或绝对路径，default 忽略绑定"},
	"mode":                {value: "MODE", description: "选择 auto、cpx、cmake-native（也可写 cmake）、cmake-external 或 env"},
	"generator":           {value: "NAME", description: "为 cmake-external 模式选择生成器，默认优先 Ninja"},
	"cmake-define":        {short: 'D', value: "KEY=VALUE", description: "为 cpx 原生读取 CMake 工程设置变量，可重复指定"},
	"env":                 {value: "DIR", description: "选择虚拟环境目录"},
	"env-name":            {value: "NAME", description: "选择工作区清单声明的命名环境"},
	"name":                {value: "NAME", description: "按工作区环境名称创建或刷新，等同 --env-name"},
	"threads":             {description: "生成 wasm32-wasip1-threads 多线程工程，自动启用 --portable"},
	"portable":            {description: "使用格式 2，声明原生环境和 wasm32-wasip1 的 portable 环境"},
	"no-dev":              {description: "排除测试目标及其开发依赖"},
	"include-self":        {description: "构建并导出当前成员自己的库"},
	"layout":              {value: "flat|isolated", description: "选择头文件布局，默认 flat"},
	"isolation":           {value: "strict|inherit", description: "选择宿主变量隔离方式，默认 strict"},
	"prompt":              {value: "TEXT", description: "指定激活后的提示符名称"},
	"clear":               {description: "允许用不同的目标、配置或成员重建环境"},
	"no-sync-env":         {description: "跳过已有环境的自动刷新"},
	"verify":              {description: "完整校验工具链后重建环境"},
	"upgrade-toolchain":   {description: "重新绑定当前发行文件中的工具链"},
	"lib":                 {description: "生成静态库工程，省略时生成可执行程序工程"},
	"c":                   {description: "生成使用 C 源文件的工程或脚本"},
	"shared":              {description: "生成共享库工程"},
	"header-only":         {description: "生成纯头文件库工程"},
	"workspace":           {description: "生成包含示例成员包的工作区"},
	"script":              {value: "FILE", description: "单文件 C/C++ 脚本路径（读写 // /// cpx 内联元数据）"},
	"edition":             {value: "STANDARD", description: "选择语言标准，例如 c++17、c++20；--c 可选 c11、c17 等"},
	"project":             {value: "PATH", description: "指定工程目录或 kaede.toml 路径"},
	"cache-dir":           {value: "DIR", description: "指定本地缓存目录（默认优先读取 KAEDE_CACHE_DIR）"},
	"registry-dir":        {value: "PATH", description: "指定本地注册表目录或离线归档 ZIP"},
	"target":              {short: 't', value: "TRIPLE", description: "选择目标平台三元组"},
	"prebuilt":            {value: "POLICY", description: "预编译策略 auto（默认）、only 或 never"},
	"profile":             {short: 'p', value: "PROFILE", description: "选择构建配置，例如 debug 或 release"},
	"features":            {value: "NAME[,NAME...]", description: "启用逗号分隔的工作区根特性"},
	"all-features":        {description: "启用所选工作区根包声明的全部特性"},
	"all-targets":         {description: "覆盖锁中全部目标、成员和特性组合"},
	"no-default-features": {description: "关闭工作区根的默认特性"},
	"condition":           {value: "KEY=VALUE", description: "设置矩阵条件，可重复指定不同的键"},
	"when":                {value: "KEY=VALUE", description: "写入依赖条件，如 --when os=linux。可重复指定不同的键，已有条件按键更新"},
	"check":               {description: "校验现有 kaede.lock 是否与清单匹配而不修改文件"},
	"locked":              {description: "要求现有 kaede.lock 完整匹配清单且不改写锁文件"},
	"frozen":              {description: "离线使用现有 kaede.lock，跳过刷新检查（与 --fetch 互斥）"},
	"offline":             {description: "严格离线模式，禁止一切网络请求"},
	"fetch":               {description: "显式联网补齐缺失的缓存对象（与 --offline 互斥）"},
	"release":             {description: "使用 release 构建配置，与 --profile 互斥"},
	"verify-toolchain":    {description: "按清单复核发行工具链，或重新试编译已绑定的本机工具链"},
	"allow-native-tools":  {description: "允许经过隔离校验的工作区原生生成器运行"},
	"verbose":             {short: 'v', description: "显示详细构建动作和缓存命中"},
	"quiet":               {short: 'q', description: "隐藏常规状态、进度和耗时摘要"},
	"package":             {short: 'p', value: "PACKAGE", description: "选择工作区成员包名（在成员目录内运行时自动推导）"},
	"workspace-package":   {value: "PACKAGE", description: "只选择指定工作区成员的目标"},
	"dev":                 {description: "操作所选包的测试专用依赖 [dev-dependencies]"},
	"public":              {description: "将依赖公开给该包的下游使用方"},
	"optional":            {description: "将依赖标记为可选"},
	"path":                {value: "DIR", description: "从所选成员的相对路径添加单个本地依赖"},
	"with":                {short: 'w', value: "SPEC", description: "为单文件脚本临时附加依赖，可重复指定"},
	"jobs":                {short: 'j', value: "N", description: "限制并行任务数，须为正整数"},
	"upgrade":             {short: 'U', description: "根据当前注册表索引升级全部依赖版本与修订"},
	"upgrade-package":     {short: 'P', value: "PACKAGE", description: "只升级指定依赖包，可重复指定"},
	"no-ide":              {description: "跳过自动维护 .kaede/ide/compile_commands.json"},
	"timings":             {description: "显示各阶段累计耗时，配合 --json 输出 timings_ms"},
	"daemon":              {description: "将构建交给已启动的本机常驻服务"},
	"ide-only":            {description: "仅生成/刷新 IDE 编译数据库与调试路径映射"},
	"output":              {short: 'o', value: "DIR", description: "指定导出库 SDK 安装前缀的目标目录"},
	"cmake":               {description: "随 SDK 导出供外部 CMake 工程使用的 cpxConfig.cmake"},
	"offline-mirror":      {value: "PATH", description: "按现有锁文件导出可离线重放的注册表目录或 ZIP"},
	"from":                {value: "NAME", description: "迁移前的逻辑注册表名称，默认 curated"},
	"to":                  {value: "NAME", description: "迁移后的逻辑注册表名称，默认 cpx"},
	"apply":               {value: "SHA256", description: "按预览摘要确认，输入或拟写入内容改变即停止"},
	"undo":                {description: "恢复已撤回的修订，使其可用于新求解"},
	"registry-name":       {value: "NAME", description: "选择注册表名称。打包时已有目录沿用原名，新目录默认为 local"},
	"page":                {value: "N", description: "按包名分页，页码从 1 开始"},
	"limit":               {value: "N", description: "每页返回的包名数，默认 20，最多 1000"},
	"artifacts-dir":       {value: "DIR", description: "指定本地预编译归档目录，归档以 SHA-256 命名"},
	"sign-key":            {value: "PEM", description: "用 PKCS#8 PEM 格式的 Ed25519 私钥签名注册表"},
	"bundle":              {description: "生成包含非系统运行库和资源的独立应用分发目录"},
	"sbom":                {description: "在 --bundle 或 SDK 导出物中生成 SPDX 2.3 JSON 物料清单"},
	"json":                {description: "将结构化结果以 JSON 写入标准输出，关闭进度输出"},
	"from-cmake":          {description: "在严格环境中采集作者侧 CMake 安装产物"},
	"format-version":      {value: "N", description: "选择 metadata JSON 格式，版本 2 还列出环境、组件和运行权限"},
	"depth":               {short: 'd', value: "N", description: "限制依赖树最大展开深度（0 仅显示根）"},
	"invert":              {description: "反转依赖树，展示每个包的反向依赖链路"},
	"recipe":              {value: "DIR", description: "指定包含 port.toml 的配方目录"},
	"source":              {value: "PATH", description: "指定本地源码目录或上游归档"},
	"fail-fast":           {description: "首个测试失败后停止派发其余测试"},
	"no-run":              {description: "仅构建所选测试目标而不执行"},
	"engine":              {value: "MODE", description: "选择 WASI 执行引擎，默认 auto，可指定 interpreter 或 compiler。多线程目标要求 compiler"},
	"max-threads":         {value: "N", description: "每个 WASI 应用最多同时运行的线程数，含主线程，默认 16，范围 1 至 64"},
	"timeout":             {value: "DURATION", description: "每个测试或 WASI 应用的最长运行时间，例如 30s 或 5m"},
	"allow-env":           {value: "NAME", description: "授权 WASI 应用读取已声明的环境变量，可重复"},
	"allow-dir":           {value: "SLOT=DIR", description: "将目录只读映射至 WASI 应用的 /SLOT，可重复"},
	"allow-write-dir":     {value: "SLOT=DIR", description: "允许 WASI 应用读写 /SLOT 下的文件，不含重命名和删除，可重复"},
	"allow-manage-dir":    {value: "SLOT=DIR", description: "允许 WASI 应用读写、重命名和删除 /SLOT 下的文件及空目录，可重复"},
	"dist":                {description: "只清理当前工程的 .kaede/dist 分发目录"},
	"dry-run":             {description: "预演操作并报告结果"},
	"max-age":             {value: "DURATION", description: "指定缓存回收时限，默认 30d"},
}

// initAllowsBareScript 判断 --script 是否只切换创建模式。
// init 的脚本路径是可选的位置参数，其他命令从选项本身取路径。
// initAllowsBareScript reports whether --script merely toggles script creation mode.
// For init the script path is an optional positional argument, whereas other commands read it from the flag value.
func initAllowsBareScript(cmd command) bool {
	return cmd.name == "init"
}

// optionTakesValue 在通用规格上处理 init --script 和 clean --env 两个无值开关，
// 保证解析器、帮助页和补全脚本采用同一规则。
// optionTakesValue applies the boolean-switch exceptions for init --script and clean --env
// on top of the shared optionSpecs so the parser, help text, and completion scripts agree.
func optionTakesValue(cmd command, key string) bool {
	return optionSpecs[key].value != "" && !(key == "script" && initAllowsBareScript(cmd)) &&
		!(key == "env" && cmd.name == "clean")
}

// diagnosticOption 等全局选项的拼写与说明在总览和各命令帮助中共用，
// 实际解析发生在 ParseInvocation。
// diagnosticOption and the related global option labels/descriptions are shared between index and command help;
// actual parsing happens in ParseInvocation.
const diagnosticOption = "--diagnostic-format json"      // 启用 JSON 错误诊断的全局选项写法。 / Global option syntax for JSON error diagnostics.
const diagnosticDescription = "以 JSON 输出错误，可放在命令前后"      // diagnosticOption 的默认中文说明。 / Default description for diagnosticOption.
const colorOption = "--color <auto|always|never>"        // 控制终端着色的全局选项写法。 / Global option syntax for terminal color control.
const colorDescription = "控制终端颜色输出（默认 auto，遵循 NO_COLOR）" // colorOption 的默认中文说明。 / Default description for colorOption.

// indexHelp 按固定分组输出命令总览和全局选项，详细模式额外提供从初始化到运行的示例。
// indexHelp writes the top-level command overview and global options in fixed groups;
// long mode additionally prints quick-start examples from init to run.
func indexHelp(w io.Writer, colorMode string, long bool) {
	ui := newTerminalUI(w, colorMode)
	fmt.Fprintf(w, "%s  %s\n\n", ui.bold("kaede"), ui.dim("极速、确定性的 C/C++ 包管理与构建工具"))
	fmt.Fprintf(w, "%s  kaede <命令> [选项]\n      kaede [全局选项]\n", ui.bold("用法"))
	// 按预设顺序分组打印命令，保证总览结构稳定易读。
	// Emit commands in a fixed group order so the overview layout stays stable.
	groups := []string{"项目与依赖", "构建与运行", "注册表与缓存", "虚拟环境", "工具"}
	for _, group := range groups {
		fmt.Fprintf(w, "\n%s\n", ui.bold(group))
		for _, cmd := range commands {
			if cmd.group != group {
				continue
			}
			fmt.Fprintf(w, "  %s %s\n", ui.cyan(fmt.Sprintf("%-26s", cmd.name)), cmd.description)
		}
	}
	fmt.Fprintf(w, "\n%s\n", ui.bold("全局选项"))
	fmt.Fprintf(w, "  %-31s %s\n", "-h, --help", "显示精简（-h）或详细（--help）帮助")
	fmt.Fprintf(w, "  %-31s %s\n", "-V, --version", "显示软件版本和主机目标")
	fmt.Fprintf(w, "  %-31s %s\n", "--licenses", "显示内置组件的第三方许可")
	fmt.Fprintf(w, "  %-31s %s\n", colorOption, colorDescription)
	fmt.Fprintf(w, "  %-31s %s\n", diagnosticOption, diagnosticDescription)
	// 仅在 --help 详细模式下展示快速开始示例。
	// Show quick-start examples only in long (--help) mode.
	if long {
		fmt.Fprintf(w, "\n%s\n", ui.bold("快速开始"))
		fmt.Fprintln(w, "  kaede init hello && cd hello && kaede run")
		fmt.Fprintln(w, "  kaede run hello.cpp")
		fmt.Fprintln(w, "  kaede run --with curated/fmt hello.cpp")
	}
	fmt.Fprintf(w, "\n%s\n", ui.dim("使用 kaede <命令> -h 查看精简用法，kaede <命令> --help 或 kaede help <命令> 查看完整说明。"))
}

// commandHelp 根据命令声明依次列出用法、子命令和可用选项。长帮助展示说明，
// 带子命令的简短帮助也保留调用示例。
// commandHelp renders usage, subcommands, and supported flags from a command definition.
// Long help adds notes; commands with subcommands also keep examples in short help.
func commandHelp(w io.Writer, cmd command, colorMode string, long bool) {
	ui := newTerminalUI(w, colorMode)
	fmt.Fprintf(w, "%s  kaede %s\n\n%s\n", ui.bold("用法"), cmd.usage, cmd.description)
	if len(cmd.subcommands) != 0 {
		fmt.Fprintf(w, "\n%s\n", ui.bold("子命令"))
		for _, sub := range cmd.subcommands {
			fmt.Fprintf(w, "  %s %s\n", ui.cyan(fmt.Sprintf("%-14s", sub.name)), sub.description)
		}
	}
	if cmd.flags != "" {
		fmt.Fprintf(w, "\n%s\n", ui.bold("选项"))
		// 严格按 cmd.flags 声明的顺序渲染选项标签、取值占位符及命令专属说明。
		// Render option labels, value placeholders, and command-specific descriptions in cmd.flags order.
		for key := range strings.FieldsSeq(cmd.flags) {
			spec := optionSpecs[key]
			label := "--" + key
			if spec.short != 0 {
				label = fmt.Sprintf("-%c, %s", spec.short, label)
			}
			val := spec.value
			if !optionTakesValue(cmd, key) {
				val = ""
			}
			if val != "" {
				label += " <" + val + ">"
			}
			desc := optionDescription(cmd.name, key, spec.description)
			fmt.Fprintf(w, "  %-31s %s\n", label, desc)
		}
		fmt.Fprintf(w, "  %-31s %s\n", "-h, --help", "显示此命令的帮助")
		fmt.Fprintf(w, "  %-31s %s\n", colorOption, colorDescription)
		fmt.Fprintf(w, "  %-31s %s\n", diagnosticOption, diagnosticDescription)
	}
	// notes 仅在 --help 详版展示；带子命令的命令即使使用 -h 也保留 examples 以便快速上手。
	// notes are shown only in long (--help) output; commands with subcommands keep examples even in -h for quick discovery.
	if long && cmd.notes != "" {
		fmt.Fprintf(w, "\n%s\n", ui.bold("说明"))
		for line := range strings.SplitSeq(cmd.notes, "\n") {
			fmt.Fprintln(w, "  "+line)
		}
	}
	if cmd.examples != "" && (long || len(cmd.subcommands) != 0) {
		fmt.Fprintf(w, "\n%s\n", ui.bold("示例"))
		for line := range strings.SplitSeq(cmd.examples, "\n") {
			fmt.Fprintln(w, "  "+line)
		}
	}
}

// optionDescription 根据当前操作解释同名选项的不同用途，其余场景直接使用共享规格表的说明。
// optionDescription returns command-specific help text when a flag has a specialized meaning,
// falling back to the shared description from optionSpecs otherwise.
func optionDescription(cmdName, key, fallback string) string {
	switch {
	case (cmdName == "prepare" || cmdName == "repair") && key == "source":
		return "指定工具链归档、本地目录或 HTTPS 镜像根地址，联网需要 --fetch"
	case cmdName == "clean" && key == "env":
		return "删除选中的项目环境，可用 --env-name 指定名称"
	case cmdName == "variants" && key == "verify":
		return "按变体收据复核缓存对象的摘要"
	case cmdName == "configure" && key == "offline":
		return "禁止 cpx 依赖解析联网，外部 CMake 配置由工程控制"
	case (cmdName == "build" || cmdName == "run") && key == "cmake":
		return "选择 CMakeLists.txt 作为 cpx 原生构建输入"
	case key == "script" && cmdName == "init":
		return "创建带 // /// cpx 内联元数据的单文件 C/C++ 脚本"
	case key == "features" && cmdName == "add":
		return "为本次添加的每个依赖启用逗号分隔的特性"
	case key == "dev" && cmdName == "remove":
		return "从所选包的测试依赖 [dev-dependencies] 中移除"
	case key == "fetch" && (cmdName == "add" || cmdName == "remove"):
		return "显式联网补齐缺失缓存对象（配置在线注册表后默认启用）"
	case key == "cache-dir" && (cmdName == "dir" || cmdName == "prune" || cmdName == "clean"):
		return "指定要操作的缓存目录（覆盖 KAEDE_CACHE_DIR）"
	default:
		return fallback
	}
}
