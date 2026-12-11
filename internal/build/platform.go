package build

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/toolchain"
)

const windowsASanDLL = "libclang_rt.asan_dynamic-x86_64.dll"

func compileFlags(opt Options, p *plan, u *unit, source string, forIDE bool) (string, []string) {
	return compileLanguageFlags(opt, p, u, source, sourceLanguage(source), forIDE)
}

func compileLanguageFlags(opt Options, p *plan, u *unit, source, driverLanguage string, forIDE bool) (string, []string) {
	language := strings.TrimSuffix(driverLanguage, "-header")
	tool, prefix := opt.Tools.CC, opt.Tools.CCArgs
	if cxxLanguage(language) {
		tool, prefix = opt.Tools.CXX, opt.Tools.CXXArgs
	}
	zig := zigToolchain(opt.Tools)
	optimization := cmp.Or(u.optimization, p.profile.Optimization)
	cpu := cpuFlags(opt.Tools, p.profile.CPU)
	if forIDE && zig {
		tool, prefix = zigIDECommand(opt.Tools, language, optimization)
		if p.profile.CPU != "" && p.profile.CPU != "baseline" {
			archFlag := "-mcpu="
			if model.ArchForTarget(opt.Tools.Target) == "x86_64" {
				archFlag = "-march="
			}
			cpu = []string{archFlag + strings.ReplaceAll(p.profile.CPU, "_", "-")}
		}
	}
	flags := slices.Clone(prefix)
	flags = append(flags, "-x", driverLanguage)
	if opt.Target == model.MSVCTarget {
		flags = append(flags, "-fms-runtime-lib="+msvcCompileRuntime(p.profile))
	}
	switch language {
	case "c++", "objective-c++":
		flags = append(flags, "-std="+u.standard)
		flags = featureFlag(flags, "exceptions", u.exceptions)
		flags = featureFlag(flags, "rtti", u.rtti)
		if opt.Target == model.WindowsTarget && p.runtime == "static" {
			flags = append(flags, "-static", "-Wno-unused-command-line-argument")
		}
	case "c", "objective-c":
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
	if language == "c" || cxxLanguage(language) || objcLanguage(language) {
		flags = append(flags, warningFlags(u.warnings, u.warningsAsErrors)...)
		flags = append(flags, sanitizerFlags(opt.Tools, p.profile.Sanitize)...)
		flags = append(flags, ltoFlags(p.profile.LTO)...)
		flags = featureFlag(flags, "function-sections", p.profile.GCSections)
		flags = featureFlag(flags, "data-sections", p.profile.GCSections)
		if u.visibility != "" {
			flags = append(flags, "-fvisibility="+u.visibility)
		}
	}
	if flag := debugFlag(u.debugInfo); flag != "" {
		flags = append(flags, flag)
	}
	flags = append(flags, cpu...)
	if language != "assembler" && model.OSForTarget(opt.Target) != "windows" {
		flags = append(flags, "-fPIC")
	}
	inputs := u.compilerInterface()
	if generated, ok := u.syntheticSources[source]; ok {
		flags = append(flags, "-iquote", u.dir)
		for _, define := range generated.defines {
			name, _, _ := strings.Cut(define, "=")
			inputs.defines = slices.DeleteFunc(inputs.defines, func(existing string) bool {
				macro, _, _ := strings.Cut(existing, "=")
				return macro == name
			})
			inputs.defines = append(inputs.defines, define)
		}
	}
	flags = inputs.includeFlags(flags)
	if language != "assembler" {
		if zig {
			// Zig defines NDEBUG based on -O. Apply the selected assertion
			// policy and explicit project macros independently of that default.
			flags = append(flags, "-UNDEBUG")
		}
		for _, define := range inputs.defines {
			flags = append(flags, "-D"+define)
		}
	}
	if forIDE {
		flags = append(flags, ideFlags(opt.Tools, language)...)
	}
	flags = append(flags, u.frameworkFlags...)
	return tool, flags
}

func featureFlag(flags []string, feature string, enabled *bool) []string {
	if enabled == nil {
		return flags
	}
	if *enabled {
		return append(flags, "-f"+feature)
	}
	return append(flags, "-fno-"+feature)
}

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

func scanFlags(flags []string) []string {
	// The scan diagnoses volatile macros in system headers even when the
	// compile suppresses warnings or treats its ordinary warnings as errors.
	return slices.DeleteFunc(slices.Clone(flags), func(flag string) bool { return flag == "-w" || flag == "-Werror" })
}

func sanitizerFlags(tools *toolchain.Tools, selected []string) []string {
	if zigToolchain(tools) {
		// Zig enables UBSan for its default debug optimization. Select it
		// explicitly so all optimization levels use the same profile policy.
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

func cpuFlags(tools *toolchain.Tools, cpu string) []string {
	if cpu == "" || cpu == "baseline" {
		return nil
	}
	if model.ArchForTarget(tools.Target) == "x86_64" && model.OSForTarget(tools.Target) == "windows" {
		return []string{"-march=" + cpu}
	}
	return []string{"-mcpu=" + cpu}
}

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
		case "macos":
			return filepath.Join("lib", "lib"+u.name+".dylib"), ""
		default:
			return filepath.Join("lib", "lib"+u.name+".so"), ""
		}
	case "bin", "test":
		if system == "windows" {
			return filepath.Join("bin", u.name+".exe"), ""
		}
		return filepath.Join("bin", u.name), ""
	default:
		return "", ""
	}
}

func selectRuntime(tools *toolchain.Tools, p *plan) error {
	if tools.Target == model.MSVCTarget {
		return selectMSVCRuntime(p)
	}
	if p.profile.CRT != "" {
		return fmt.Errorf("TARGET_UNSUPPORTED: crt requires %s", model.MSVCTarget)
	}
	system := model.OSForTarget(tools.Target)
	if zigToolchain(tools) && slices.Contains(p.profile.Sanitize, "address") {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: embedded Zig toolchain %s has no address sanitizer runtime for %s", tools.ID, tools.Target)
	}
	if system == "windows" && slices.Contains(p.profile.Sanitize, "address") {
		if _, ok := tools.VerifiedFile("x86_64-w64-mingw32/bin/" + windowsASanDLL); !ok {
			return fmt.Errorf("TARGET_RESOURCE_MISSING: embedded toolchain %s has no verified address sanitizer runtime for %s", tools.ID, tools.Target)
		}
	}
	if zigToolchain(tools) && system == "macos" && (p.profile.LTO == "thin" || p.profile.LTO == "full") {
		return fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: embedded Zig toolchain %s does not support %s LTO for %s", tools.ID, p.profile.LTO, tools.Target)
	}
	if p.profile.LTO == "thin" || p.profile.LTO == "full" {
		for _, u := range p.units {
			if u.cABI != nil {
				return fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: %s requires native objects for C ABI verification, which cannot verify LTO bitcode", u.key)
			}
		}
	}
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

func linkFlags(opt Options, p *plan, u *unit, main, importLib string) (string, []string) {
	tool, flags := opt.Tools.CC, slices.Clone(opt.Tools.CCArgs)
	useCXX := p.useCXX && !u.cABIBoundary()
	if useCXX {
		tool, flags = opt.Tools.CXX, slices.Clone(opt.Tools.CXXArgs)
	}
	if zigToolchain(opt.Tools) {
		// The linker receives ordinary object files, so this sets Zig's driver
		// mode without optimizing the C/C++ translation units or building UBSan.
		flags = append(flags, "-O2")
		if flag := debugFlag(u.debugInfo); flag != "" {
			flags = append(flags, flag)
		}
	}
	flags = append(flags, sanitizerFlags(opt.Tools, p.profile.Sanitize)...)
	flags = append(flags, ltoFlags(p.profile.LTO)...)
	flags = append(flags, linkOptimizationFlags(p.profile, model.OSForTarget(opt.Target))...)
	flags = append(flags, cpuFlags(opt.Tools, p.profile.CPU)...)
	if u.kind == "sharedlib" {
		flags = append(flags, "-shared")
	}
	switch model.OSForTarget(opt.Target) {
	case "windows":
		flags = append(flags, "-Wl,--no-insert-timestamp")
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
		if useCXX && p.runtimeLibrary != "" {
			flags = append(flags, "-nostdlib++")
		}
		if u.kind == "sharedlib" {
			flags = append(flags, "-Wl,-rpath,$ORIGIN", "-Wl,-soname,"+filepath.Base(main))
		} else {
			flags = append(flags, "-Wl,-rpath,$ORIGIN/../lib")
		}
	case "macos":
		if u.kind == "sharedlib" {
			flags = append(flags, "-Wl,-install_name,@rpath/"+filepath.Base(main), "-Wl,-rpath,@loader_path")
		} else {
			flags = append(flags, "-Wl,-rpath,@executable_path/../lib")
		}
	}
	return tool, flags
}

func linkOptimizationFlags(profile model.Profile, system string) []string {
	var flags []string
	if profile.GCSections != nil {
		if system == "macos" {
			if *profile.GCSections {
				flags = append(flags, "-Wl,-dead_strip")
			}
		} else if *profile.GCSections {
			flags = append(flags, "-Wl,--gc-sections")
		} else {
			flags = append(flags, "-Wl,--no-gc-sections")
		}
	}
	switch profile.Strip {
	case "debuginfo":
		if system == "macos" {
			flags = append(flags, "-Wl,-S")
		} else {
			flags = append(flags, "-Wl,--strip-debug")
		}
	case "symbols":
		if system == "macos" {
			flags = append(flags, "-Wl,-x,-S")
		} else {
			flags = append(flags, "-Wl,--strip-all")
		}
	}
	return flags
}

func appendWholeArchive(args []string, target, file string) []string {
	if model.OSForTarget(target) == "macos" {
		return append(args, "-Xlinker", "-force_load", "-Xlinker", file)
	}
	return append(args, "-Wl,--whole-archive", file, "-Wl,--no-whole-archive")
}

func systemLibraries(tools *toolchain.Tools, names []string) (flags, files []string, err error) {
	frameworkRootAdded := false
	for _, value := range names {
		name, framework, ok := platform.ParseSystemLibrary(value)
		if !ok {
			return nil, nil, fmt.Errorf("invalid target system library %q", value)
		}
		if framework {
			stub, err := checkedFramework(tools, name)
			if err != nil {
				return nil, nil, err
			}
			if !frameworkRootAdded {
				flags = append(flags, frameworkRootFlags(tools)...)
				frameworkRootAdded = true
			}
			flags = append(flags, "-framework", name)
			files = append(files, stub)
			continue
		}
		if tools.Target == model.MacOSTarget && name == "objc" {
			stub, err := objcRuntimeFile(tools)
			if err != nil {
				return nil, nil, err
			}
			flags = append(flags, stub)
			files = append(files, stub)
			continue
		}
		if zigToolchain(tools) && !zigSystemLibrary(tools.Target, name) {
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
		if model.OSForTarget(tools.Target) == "windows" && tools.Root != "" && platform.WindowsSystemDLL(name+".dll") {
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

func checkedFramework(tools *toolchain.Tools, name string) (string, error) {
	stub, baseline := platform.DarwinFrameworkStub(name)
	if model.OSForTarget(tools.Target) != "macos" || !baseline {
		return "", fmt.Errorf("TARGET_UNSUPPORTED: framework %s is unavailable in the %s baseline", name, tools.Target)
	}
	file, ok := tools.VerifiedFile(stub)
	if !ok {
		return "", fmt.Errorf("TARGET_RESOURCE_MISSING: framework %s has no verified stub in the private %s SDK", name, tools.Target)
	}
	return file, nil
}

func frameworkRootFlags(tools *toolchain.Tools) []string {
	sdk := filepath.Join(tools.Root, filepath.FromSlash(platform.DarwinSDKDirectory))
	directory := filepath.Join(tools.Root, filepath.FromSlash(platform.DarwinFrameworkDirectory))
	return []string{"-isysroot", sdk, "-F", directory}
}

func configureFrameworks(tools *toolchain.Tools, p *plan) error {
	hasFrameworks := make(map[*unit]bool)
	for _, u := range p.units {
		for _, value := range u.systemLibraries {
			name, framework, valid := platform.ParseSystemLibrary(value)
			if !valid || !framework {
				continue
			}
			if _, err := checkedFramework(tools, name); err != nil {
				return fmt.Errorf("%s: %w", u.key, err)
			}
			hasFrameworks[u] = true
		}
	}
	if len(hasFrameworks) == 0 {
		return nil
	}
	for _, u := range p.units {
		if hasFrameworks[u] || slices.ContainsFunc(u.linkInputs(), func(dependency *unit) bool { return hasFrameworks[dependency] }) {
			u.frameworkFlags = frameworkRootFlags(tools)
		}
	}
	return nil
}

func zigSystemLibrary(target, name string) bool {
	if model.OSForTarget(target) == "macos" {
		return slices.Contains([]string{"System", "c", "m", "pthread", "dl"}, name)
	}
	return slices.Contains([]string{"c", "m", "pthread", "dl", "rt", "util", "resolv"}, name)
}

func cleanEnvironment(opt Options) ([]string, error) {
	temp := filepath.Join(opt.CacheDir, "tool-tmp")
	if err := os.MkdirAll(temp, 0o700); err != nil {
		return nil, err
	}
	toolDirs := unique([]string{filepath.Dir(opt.Tools.CC), filepath.Dir(opt.Tools.CXX), filepath.Dir(opt.Tools.AR)})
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

func zigToolchain(tools *toolchain.Tools) bool {
	return tools.Flavor == "zig" || strings.EqualFold(strings.TrimSuffix(filepath.Base(tools.CC), ".exe"), "zig")
}

func zigClangTarget(tools *toolchain.Tools) string {
	target := tools.Target
	if model.OSForTarget(target) == "macos" {
		target = "arm64-apple-macosx"
		if deployment, ok := strings.CutPrefix(tools.CompilerTarget, "aarch64-macos."); ok {
			version, _, _ := strings.Cut(deployment, "...")
			target += version
		}
	}
	return target
}

func zigIDECommand(tools *toolchain.Tools, language, optimization string) (string, []string) {
	tool := "clang"
	flags := []string{"--target=" + zigClangTarget(tools), "-nostdinc"}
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
		// Zig's libc++ headers rely on these defines in place of a generated __config_site.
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

func ideFlags(tools *toolchain.Tools, language string) []string {
	root := tools.Root
	if zigToolchain(tools) {
		lib := filepath.Join(root, "lib")
		var include []string
		if cxxLanguage(language) {
			include = append(include, filepath.Join(lib, "libcxx", "include"), filepath.Join(lib, "libcxxabi", "include"))
		}
		include = append(include, filepath.Join(lib, "include"))
		sys := filepath.Join(lib, "libc", "include")
		if model.OSForTarget(tools.Target) == "macos" {
			include = append(include, filepath.Join(sys, "any-macos-any"))
		} else {
			for _, dir := range []string{"x86_64-linux-gnu", "generic-glibc", "x86-linux-any", "any-linux-any"} {
				include = append(include, filepath.Join(sys, dir))
			}
			include = append(include, filepath.Join(lib, "libunwind", "include"))
		}
		// Mirror Zig's header search order for the Clang driver.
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

func systemIncludes(flags, directories []string) []string {
	for _, dir := range directories {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			flags = append(flags, "-isystem", dir)
		}
	}
	return flags
}
