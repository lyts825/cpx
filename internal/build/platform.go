package build

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
)

// windowsASanDLL 指定 Windows 上 AddressSanitizer 使用的动态运行库名，供构建和分发时定位配套 DLL。
const windowsASanDLL = "libclang_rt.asan_dynamic-x86_64.dll"

// compileFlags 根据源文件后缀选取编译语言，真实任务与 IDE 共用同一套目标配置。
func compileFlags(opt Options, p *plan, u *unit, source string, forIDE bool) (string, []string) {
	return compileLanguageFlags(opt, p, u, source, sourceLanguage(source), forIDE)
}

// compileLanguageFlags 以驱动默认参数为基础，依次合并语言标准、目标特性、优化和包含接口。
// 生成预编译头时保留驱动的 -header 模式，其他参数仍按对应的 C 或 C++ 语言处理。
func compileLanguageFlags(opt Options, p *plan, u *unit, source, driverLanguage string, forIDE bool) (string, []string) {
	language := strings.TrimSuffix(driverLanguage, "-header")
	if opt.Tools.CL() {
		return opt.Tools.CC, clCompileFlags(opt, p, u, source, language)
	}
	tool, prefix := opt.Tools.CC, opt.Tools.CCArgs
	if cxxLanguage(language) {
		tool, prefix = opt.Tools.CXX, opt.Tools.CXXArgs
	}
	zig := zigToolchain(opt.Tools)
	optimization := cmp.Or(u.optimization, p.profile.Optimization)
	cpu := cpuFlags(opt.Tools, p.profile.CPU)
	// IDE 直接调用 Clang，需把 Zig 的目标和 CPU 选项转换成 Clang 可以识别的形式。
	if forIDE && zig {
		tool, prefix = zigIDECommand(opt.Tools, language, optimization)
		if p.profile.CPU != "" && p.profile.CPU != "baseline" {
			cpu = []string{"-march=" + strings.ReplaceAll(p.profile.CPU, "_", "-")}
		}
	}
	flags := slices.Clone(prefix)
	flags = append(flags, "-x", driverLanguage)
	if opt.Target == model.MSVCTarget {
		flags = append(flags, "-fms-runtime-lib="+msvcCompileRuntime(p.profile))
	}
	switch language {
	case "c++":
		flags = append(flags, "-std="+u.standard)
		flags = featureFlag(flags, "exceptions", u.exceptions)
		flags = featureFlag(flags, "rtti", u.rtti)
		if opt.Target == model.WindowsTarget && p.runtime == "static" {
			flags = append(flags, "-static")
			if !opt.Tools.GCC() {
				flags = append(flags, "-Wno-unused-command-line-argument")
			}
		}
	case "c":
		if u.cStandard != "" {
			flags = append(flags, "-std="+u.cStandard)
		}
		if u.cABI != nil {
			flags = append(flags, "-include", u.cABI.header)
		}
	}
	if language != "assembler" {
		flags = append(flags, "-O"+optimization)
	}
	if language == "c" || cxxLanguage(language) {
		flags = append(flags, warningFlags(u.warnings, u.warningsAsErrors)...)
		flags = append(flags, sanitizerFlags(opt.Tools, p.profile.Sanitize)...)
		flags = append(flags, driverLTO(opt.Tools, p.profile.LTO)...)
		flags = featureFlag(flags, "function-sections", p.profile.GCSections)
		flags = featureFlag(flags, "data-sections", p.profile.GCSections)
		if u.visibility != "" {
			flags = append(flags, "-fvisibility="+u.visibility)
		}
	}
	if opt.Tools.GCC() && u.debugInfo == "line-tables" {
		flags = append(flags, "-g1")
	} else if flag := debugFlag(u.debugInfo); flag != "" {
		flags = append(flags, flag)
	}
	flags = append(flags, cpu...)
	if language != "assembler" && model.OSForTarget(opt.Target) == "linux" {
		flags = append(flags, "-fPIC")
	}
	inputs, synthetic := sourceInterface(u, source)
	if synthetic {
		flags = append(flags, "-iquote", u.dir)
	}
	flags = inputs.includeFlags(flags)
	if language != "assembler" {
		if zig {
			// Zig 会根据优化级别定义 NDEBUG。先清除默认值，再应用项目的断言策略和显式宏。
			flags = append(flags, "-UNDEBUG")
		}
		for _, define := range inputs.defines {
			flags = append(flags, "-D"+define)
		}
	}
	if forIDE {
		flags = append(flags, ideFlags(opt.Tools, language)...)
	}
	return tool, flags
}

// sourceInterface 构造当前源文件的编译接口。合成源文件按宏名替换已有定义，
// 返回值标明是否需要补充包目录。
func sourceInterface(u *unit, source string) (compilationInterface, bool) {
	inputs := u.compilerInterface()
	generated, synthetic := u.syntheticSources[source]
	if synthetic {
		for _, define := range generated.defines {
			name, _, _ := strings.Cut(define, "=")
			inputs.defines = slices.DeleteFunc(inputs.defines, func(existing string) bool {
				macro, _, _ := strings.Cut(existing, "=")
				return macro == name
			})
			inputs.defines = append(inputs.defines, define)
		}
	}
	return inputs, synthetic
}

// featureFlag 将三态特性转换为显式开启、显式关闭或沿用驱动默认值。
func featureFlag(flags []string, feature string, enabled *bool) []string {
	if enabled == nil {
		return flags
	}
	if *enabled {
		return append(flags, "-f"+feature)
	}
	return append(flags, "-fno-"+feature)
}

// warningFlags 按警告级别累加诊断选项，是否将警告视作错误由单独的开关决定。
func warningFlags(mode string, errors *bool) []string {
	var flags []string
	switch mode {
	case "none":
		flags = append(flags, "-w")
	case "all":
		flags = append(flags, "-Wall")
	case "extra":
		flags = append(flags, "-Wall", "-Wextra")
	case "pedantic":
		flags = append(flags, "-Wall", "-Wextra", "-Wpedantic")
	}
	if errors != nil && *errors {
		flags = append(flags, "-Werror")
	}
	return flags
}

// scanFlags 为依赖扫描复制编译选项，独立控制扫描诊断的严重级别。
func scanFlags(flags []string) []string {
	// 即使正常编译关闭警告或把普通警告升级为错误，扫描仍需专门检查系统头里的易变宏。
	return slices.DeleteFunc(slices.Clone(flags), func(flag string) bool { return flag == "-w" || flag == "-Werror" })
}

// sanitizerFlags 按工具链生成运行时检查选项。多项检查按名称排序，
// 使等价选择得到一致的命令参数。
func sanitizerFlags(tools *toolchain.Tools, selected []string) []string {
	if zigToolchain(tools) {
		// Zig 默认在调试优化下启用 UBSan，这里显式设置以保持不同优化级别下的配置一致。
		if len(selected) == 0 {
			return []string{"-fno-sanitize=all"}
		}
		return []string{"-fsanitize=undefined"}
	}
	if len(selected) == 0 {
		return nil
	}
	names := slices.Clone(selected)
	slices.Sort(names)
	return []string{"-fsanitize=" + strings.Join(names, ",")}
}

// ltoFlags 把关闭、精简或完整链接时优化映射为 Clang 选项，未选择时沿用默认值。
func ltoFlags(mode string) []string {
	switch mode {
	case "none":
		return []string{"-fno-lto"}
	case "thin", "full":
		return []string{"-flto=" + mode}
	default:
		return nil
	}
}

// driverLTO 对 GCC 的完整链接时优化使用其支持的无参数写法。
func driverLTO(t *toolchain.Tools, mode string) []string {
	if t.GCC() && mode == "full" {
		return []string{"-flto"}
	}
	return ltoFlags(mode)
}

// debugFlag 选择完整调试信息、仅行号表或显式关闭调试信息的参数。
func debugFlag(level string) string {
	switch level {
	case "full":
		return "-g"
	case "line-tables":
		return "-gline-tables-only"
	case "none":
		return "-g0"
	default:
		return ""
	}
}

// cpuFlags 保留基线 CPU 的驱动默认值，按目标和本机 GNU 工具链选择架构或处理器参数。
func cpuFlags(tools *toolchain.Tools, cpu string) []string {
	if cpu == "" || cpu == "baseline" {
		return nil
	}
	if model.OSForTarget(tools.Target) == "windows" || tools.HostGNU() {
		return []string{"-march=" + cpu}
	}
	return []string{"-mcpu=" + cpu}
}

// outputNames 计算视图内的主产物与导入库相对路径。
// Windows 共享库区分运行时 DLL 与供链接的库文件。
func outputNames(target string, u *unit) (main, importLib string) {
	system := model.OSForTarget(target)
	switch u.kind {
	case "staticlib":
		if target == model.MSVCTarget {
			return filepath.Join("lib", u.name+".lib"), ""
		}
		return filepath.Join("lib", "lib"+u.name+".a"), ""
	case "sharedlib":
		switch system {
		case "windows":
			if target == model.MSVCTarget {
				return filepath.Join("bin", u.name+".dll"), filepath.Join("lib", u.name+".lib")
			}
			return filepath.Join("bin", u.name+".dll"), filepath.Join("lib", "lib"+u.name+".dll.a")
		default:
			return filepath.Join("lib", "lib"+u.name+".so"), ""
		}
	case "bin", "test":
		if model.IsWASI(target) {
			return filepath.Join("bin", u.name+".wasm"), ""
		}
		if system == "windows" {
			return filepath.Join("bin", u.name+".exe"), ""
		}
		return filepath.Join("bin", u.name), ""
	default:
		return "", ""
	}
}

// selectRuntime 在安排动作前检查平台与工具链能力，
// 并为整个构建计划确定兼容的运行库和需要分发的文件。
func selectRuntime(tools *toolchain.Tools, p *plan) error {
	if tools.Local != nil {
		if err := validateLocalPlan(tools, p); err != nil {
			return err
		}
	}
	// WASI 目标限定运行时能力，先拒绝显式要求的不支持特性，再为未指定的单元关闭异常和 RTTI。
	if model.IsWASI(tools.Target) {
		if p.profile.CPU != "" && p.profile.CPU != "baseline" || p.profile.CXXRuntime == "shared" || p.profile.CRT != "" ||
			len(p.profile.Sanitize) > 0 || p.profile.LTO != "" && p.profile.LTO != "off" {
			return fmt.Errorf("TARGET_UNSUPPORTED: %s requires the baseline CPU and static unsanitized runtime without LTO or a native CRT", tools.Target)
		}
		for _, u := range p.units {
			if u.prebuilt != nil || u.kind == "sharedlib" || u.subsystem != "" || u.cABI != nil {
				return fmt.Errorf("TARGET_UNSUPPORTED: %s requires native binaries, shared libraries or system facilities unavailable on %s", u.key, tools.Target)
			}
			if _, _, err := systemLibraries(tools, u.systemLibraries); err != nil {
				return fmt.Errorf("%s: %w", u.key, err)
			}
			if u.exceptions != nil && *u.exceptions || u.rtti != nil && *u.rtti {
				return fmt.Errorf("TARGET_UNSUPPORTED: %s requires exceptions or RTTI on %s", u.key, tools.Target)
			}
			disabled := false
			u.exceptions, u.rtti = &disabled, &disabled
		}
	}
	if tools.Target == model.MSVCTarget {
		return selectMSVCRuntime(p)
	}
	if p.profile.CRT != "" {
		return fmt.Errorf("TARGET_UNSUPPORTED: crt requires %s", model.MSVCTarget)
	}
	system := model.OSForTarget(tools.Target)
	if tools.Flavor == "clang-linux" && len(p.profile.Sanitize) != 0 {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: Linux cross sysroot has no sanitizer runtime")
	}
	if zigToolchain(tools) && slices.Contains(p.profile.Sanitize, "address") {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: embedded Zig toolchain %s has no address sanitizer runtime for %s", tools.ID, tools.Target)
	}
	if system == "windows" && slices.Contains(p.profile.Sanitize, "address") {
		if _, ok := tools.VerifiedFile("x86_64-w64-mingw32/bin/" + windowsASanDLL); !ok {
			return fmt.Errorf("TARGET_RESOURCE_MISSING: embedded toolchain %s has no verified address sanitizer runtime for %s", tools.ID, tools.Target)
		}
	}
	// C ABI 验证依赖可直接读取的原生对象符号，不能把尚需链接时优化的位码交给该验证流程。
	if p.profile.LTO == "thin" || p.profile.LTO == "full" {
		for _, u := range p.units {
			if u.cABI != nil {
				return fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: %s requires native objects for C ABI verification, which cannot verify LTO bitcode", u.key)
			}
		}
	}
	// 自动模式下按共享库需求选择 C++ 运行库。没有使用 C++ 的计划单独标记，避免引入额外运行库。
	p.runtime = p.profile.CXXRuntime
	if p.runtime == "auto" || p.runtime == "" {
		p.runtime = "static"
		if p.shared {
			p.runtime = "shared"
		}
	}
	if !p.useCXX {
		p.runtime = "c-only"
		return nil
	}
	if p.runtime == "static" && p.shared {
		return fmt.Errorf("RUNTIME_ABI_CONFLICT: %s on %s includes a shared library and requires a shared C++ runtime", p.root.key, tools.Target)
	}
	if p.runtime != "shared" {
		return nil
	}
	switch system {
	case "windows":
		return nil
	case "linux":
		if tools.HostGNU() {
			return nil
		}
		// 查找随工具链提供的共享运行库，并提前排除与项目输出同名的情况。
		for _, dir := range tools.RuntimeDirs {
			file := filepath.Join(dir, "libcpx-cxx.so")
			if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() {
				for _, u := range p.units {
					output, _ := outputNames(tools.Target, u)
					if filepath.Base(output) == filepath.Base(file) {
						return fmt.Errorf("RUNTIME_NAME_CONFLICT: %s and the embedded C++ runtime both provide %s", u.key, filepath.Base(file))
					}
				}
				p.runtimeLibrary = file
				return nil
			}
		}
	}
	return fmt.Errorf("TARGET_UNSUPPORTED: embedded toolchain %s lacks a verified shared C++ runtime for %s (%s)", tools.ID, tools.Target, p.root.key)
}

// linkFlags 按语言边界选择链接驱动，合并运行库、优化及目标平台的动态装载参数。
func linkFlags(opt Options, p *plan, u *unit, main, importLib string) (string, []string) {
	tool, flags := opt.Tools.CC, slices.Clone(opt.Tools.CCArgs)
	useCXX := p.useCXX && !u.cABIBoundary()
	if useCXX {
		tool, flags = opt.Tools.CXX, slices.Clone(opt.Tools.CXXArgs)
	}
	if zigToolchain(opt.Tools) {
		// 链接阶段已拿到普通对象文件。这里的优化级别用于选择 Zig 驱动模式，
		// 避免默认构建 UBSan，不会重新优化 C 或 C++ 翻译单元。
		flags = append(flags, "-O2")
		if flag := debugFlag(u.debugInfo); flag != "" {
			flags = append(flags, flag)
		}
	}
	flags = append(flags, sanitizerFlags(opt.Tools, p.profile.Sanitize)...)
	flags = append(flags, driverLTO(opt.Tools, p.profile.LTO)...)
	flags = append(flags, linkOptimizationFlags(p.profile)...)
	flags = append(flags, cpuFlags(opt.Tools, p.profile.CPU)...)
	if opt.Tools.HostGNU() && !opt.Tools.GCC() {
		flags = append(flags, "--ld-path="+opt.Tools.Linker)
	}
	if u.kind == "sharedlib" {
		flags = append(flags, "-shared")
	}
	switch model.OSForTarget(opt.Target) {
	case "wasi":
		flags = append(flags, platform.WASILinkArgs(opt.Target)...)
		if u.debugInfo == "none" {
			flags = append(flags, "-Wl,--strip-all")
		}
	case "windows":
		if !zigToolchain(opt.Tools) {
			flags = append(flags, "-Wl,--no-insert-timestamp")
		}
		if p.runtime == "static" && useCXX {
			flags = append(flags, "-static")
		}
		if u.kind == "sharedlib" {
			flags = append(flags, "-Xlinker", "--out-implib", "-Xlinker", importLib)
			if u.visibility == "hidden" {
				flags = append(flags, "-Wl,--exclude-all-symbols")
			}
		}
		if u.subsystem != "" {
			flags = append(flags, "-Wl,--subsystem,"+u.subsystem)
		}
	case "linux":
		if opt.Tools.HostGNU() && p.runtime != "shared" {
			flags = append(flags, "-static-libgcc")
			if useCXX {
				flags = append(flags, "-static-libstdc++")
			}
		}
		// 计划显式提供 C++ 运行库时，禁止驱动再自动链接一份默认实现。
		if useCXX && p.runtimeLibrary != "" {
			flags = append(flags, "-nostdlib++")
		}
		if u.kind == "sharedlib" {
			flags = append(flags, "-Wl,-rpath,$ORIGIN", "-Wl,-soname,"+filepath.Base(main))
		} else {
			flags = append(flags, "-Wl,-rpath,$ORIGIN/../lib")
		}
	}
	return tool, flags
}

// linkOptimizationFlags 分别控制未引用节的回收以及从最终二进制中去掉调试信息或符号的范围。
func linkOptimizationFlags(profile model.Profile) []string {
	var flags []string
	if profile.GCSections != nil {
		if *profile.GCSections {
			flags = append(flags, "-Wl,--gc-sections")
		} else {
			flags = append(flags, "-Wl,--no-gc-sections")
		}
	}
	switch profile.Strip {
	case "debuginfo":
		flags = append(flags, "-Wl,--strip-debug")
	case "symbols":
		flags = append(flags, "-Wl,--strip-all")
	}
	return flags
}

// appendWholeArchive 用成对选项包住当前归档，避免整库链接的设置延续到后面的库。
func appendWholeArchive(args []string, file string) []string {
	return append(args, "-Wl,--whole-archive", file, "-Wl,--no-whole-archive")
}

// systemLibraries 验证目标平台支持的系统库，
// 分别返回有序链接参数和需要纳入动作输入的实际库文件。
func systemLibraries(tools *toolchain.Tools, names []string) (flags, files []string, err error) {
	for _, value := range names {
		name, ok := platform.ParseSystemLibrary(value)
		if !ok {
			return nil, nil, fmt.Errorf("invalid target system library %q", value)
		}
		if model.IsWASI(tools.Target) && !platform.WASISystemLibrary(tools.Target, name) {
			return nil, nil, fmt.Errorf("TARGET_UNSUPPORTED: system library %s is unavailable on %s", name, tools.Target)
		}
		if tools.Flavor == "clang-linux" && zigSystemLibrary(name) {
			// 该驱动已显式链接锁定版本的 glibc 桩库，不能再按通用库名重复查找。
			continue
		}
		if zigToolchain(tools) && tools.Target == model.WindowsTarget {
			if !platform.WindowsSystemDLL(name + ".dll") {
				return nil, nil, fmt.Errorf("TARGET_UNSUPPORTED: %s is not a Windows system library", name)
			}
			flags = append(flags, "-l"+name)
			continue
		}
		if (zigToolchain(tools) || tools.Flavor == "clang-linux") && !zigSystemLibrary(name) {
			return nil, nil, fmt.Errorf("TARGET_UNSUPPORTED: %s is unavailable in the %s system library baseline", name, tools.Target)
		}
		if tools.Target == model.MSVCTarget {
			file, err := msvcSystemLibrary(tools.Root, name)
			if err != nil {
				return nil, nil, err
			}
			flags, files = append(flags, file), append(files, file)
			continue
		}
		if model.OSForTarget(tools.Target) == "windows" && !tools.HostGNU() && tools.Root != "" && platform.WindowsSystemDLL(name+".dll") {
			stub := filepath.Join("x86_64-w64-mingw32", "lib", "lib"+strings.ToLower(name)+".a")
			root, err := os.OpenRoot(tools.Root)
			if err != nil {
				return nil, nil, err
			}
			info, err := root.Stat(stub)
			root.Close()
			if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
				return nil, nil, fmt.Errorf("TARGET_RESOURCE_MISSING: system library %s has no import archive in the private %s sysroot", name, tools.Target)
			}
			file := filepath.Join(tools.Root, stub)
			flags = append(flags, file)
			files = append(files, file)
			continue
		}
		flags = append(flags, "-l"+name)
	}
	return flags, files, nil
}

// zigSystemLibrary 列出受支持的 Linux 工具链基线可解析的系统库名。
func zigSystemLibrary(name string) bool {
	return slices.Contains([]string{"c", "m", "pthread", "dl", "rt", "util", "resolv"}, name)
}

// cleanEnvironment 为工具进程单独构造环境，
// 限定可执行文件搜索目录、区域设置、时间基准和临时目录。
func cleanEnvironment(opt Options) ([]string, error) {
	temp := filepath.Join(opt.CacheDir, "tool-tmp")
	if err := os.MkdirAll(temp, 0o700); err != nil {
		return nil, err
	}
	toolDirs := unique([]string{filepath.Dir(opt.Tools.CC), filepath.Dir(opt.Tools.CXX), filepath.Dir(opt.Tools.AR)})
	if opt.Tools.HostGNU() {
		toolDirs = unique(append(toolDirs, filepath.Dir(opt.Tools.Linker)))
		if model.OSForTarget(opt.Tools.Target) == "linux" {
			// 即使 GCC 安装在非系统目录，它仍会单独调用系统汇编器。
			toolDirs = unique(append(toolDirs, "/usr/bin", "/bin"))
		}
	}
	env := []string{"PATH=" + strings.Join(toolDirs, string(os.PathListSeparator)), "LANG=C", "LC_ALL=C", "SOURCE_DATE_EPOCH=0", "TMPDIR=" + temp, "TMP=" + temp, "TEMP=" + temp}
	if model.OSForTarget(toolchain.HostTarget()) == "windows" {
		for _, key := range []string{"SystemRoot", "SystemDrive", "WINDIR"} {
			if value, ok := os.LookupEnv(key); ok {
				env = append(env, key+"="+value)
			}
		}
	}
	if zigToolchain(opt.Tools) {
		root := opt.Tools.ZigCacheDir(opt.CacheDir)
		for _, dir := range []string{"global", "local"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
				return nil, err
			}
			env = append(env, "ZIG_"+strings.ToUpper(dir)+"_CACHE_DIR="+filepath.Join(root, dir))
		}
	}
	return env, nil
}

// zigToolchain 根据工具链类型或编译器文件名识别 Zig 包装器，兼容 Windows 可执行文件后缀。
func zigToolchain(tools *toolchain.Tools) bool {
	return tools.Flavor == "zig" || strings.EqualFold(strings.TrimSuffix(filepath.Base(tools.CC), ".exe"), "zig")
}

// zigIDECommand 将 Zig 的目标、glibc 版本和 libc++ 配置转换为 IDE 可识别的 Clang 命令。
func zigIDECommand(tools *toolchain.Tools, language, optimization string) (string, []string) {
	tool := "clang"
	flags := []string{"--target=" + tools.Target, "-nostdinc"}
	if _, glibc, ok := strings.Cut(tools.CompilerTarget, "-gnu."); ok {
		_, minor, _ := strings.Cut(glibc, ".")
		minor, _, _ = strings.Cut(minor, ".")
		if minor != "" {
			flags = append(flags, "-D__GLIBC_MINOR__="+minor)
		}
	}
	hardening := "_LIBCPP_HARDENING_MODE_DEBUG"
	if optimization != "0" && optimization != "g" {
		hardening = "_LIBCPP_HARDENING_MODE_NONE"
	}
	if cxxLanguage(language) {
		tool = "clang++"
		// Zig 的 libc++ 头文件依靠这组宏补足通常由 __config_site 生成的配置。
		flags = append(flags,
			"-D_LIBCPP_DISABLE_VISIBILITY_ANNOTATIONS",
			"-D_LIBCPP_HAS_NO_VENDOR_AVAILABILITY_ANNOTATIONS",
			"-D_LIBCXXABI_DISABLE_VISIBILITY_ANNOTATIONS",
			"-D_LIBCPP_PSTL_BACKEND_SERIAL",
			"-D_LIBCPP_ABI_VERSION=1",
			"-D_LIBCPP_ABI_NAMESPACE=__1",
			"-D_LIBCPP_HARDENING_MODE="+hardening,
		)
	}
	return tool, flags
}

// ideFlags 对需要补充搜索路径的工具链，构造 IDE 所用的资源目录和系统包含目录。
func ideFlags(tools *toolchain.Tools, language string) []string {
	if tools.HostGNU() {
		return nil
	}
	root := tools.Root
	if model.IsWASI(tools.Target) || tools.Flavor == "clang-linux" {
		return nil
	} // 驱动参数已指定目标系统根目录。
	if zigToolchain(tools) {
		lib := filepath.Join(root, "lib")
		var include []string
		if cxxLanguage(language) {
			include = append(include, filepath.Join(lib, "libcxx", "include"), filepath.Join(lib, "libcxxabi", "include"))
		}
		include = append(include, filepath.Join(lib, "include"))
		sys := filepath.Join(lib, "libc", "include")
		dirs := []string{"x86_64-linux-gnu", "generic-glibc", "x86-linux-any", "any-linux-any"}
		if tools.Target == model.WindowsTarget {
			dirs = []string{"x86-windows-gnu", "any-windows-any"}
		}
		for _, dir := range dirs {
			include = append(include, filepath.Join(sys, dir))
		}
		include = append(include, filepath.Join(lib, "libunwind", "include"))
		// 直接使用 Clang 时仍需复现 Zig 的头文件查找顺序。
		return systemIncludes([]string{"-resource-dir", lib, "--sysroot=" + filepath.Join(lib, "libc")}, include)
	}
	sys := filepath.Join(root, "x86_64-w64-mingw32")
	var flags []string
	var resourceIncludes string
	if tools.ClangResourceDir != "" {
		resourceIncludes = filepath.Join(tools.ClangResourceDir, "include")
	}
	if cxxLanguage(language) {
		flags = systemIncludes(flags, []string{filepath.Join(sys, "include", "c++", "v1"), filepath.Join(root, "include", "c++", "v1")})
	}
	return systemIncludes(flags, []string{resourceIncludes, filepath.Join(sys, "include"), filepath.Join(sys, "usr", "include"), filepath.Join(root, "include")})
}

// systemIncludes 按给定顺序追加实际存在的系统头文件目录，
// 跳过当前工具链没有安装的候选目录。
func systemIncludes(flags, directories []string) []string {
	for _, dir := range directories {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			flags = append(flags, "-isystem", dir)
		}
	}
	return flags
}
