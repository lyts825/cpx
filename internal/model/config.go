package model

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"kaede/internal/platform"
)

// 复用平台层的目标三元组，让清单条件、求解矩阵与工具链选择使用同一套平台标识。
const (
	WindowsTarget     = platform.WindowsTarget
	MSVCTarget        = platform.MSVCTarget
	LinuxTarget       = platform.LinuxTarget
	WASITarget        = platform.WASITarget
	WASIThreadsTarget = platform.WASIThreadsTarget
)

// HostTarget 返回当前进程所在主机的平台标识，交叉构建时它与产物平台可能不同。
func HostTarget() string {
	return platform.HostTarget()
}

// IsWASI 识别单线程和共享内存线程两种 WASI 目标。
func IsWASI(target string) bool { return platform.IsWASI(target) }

// SupportedTarget 仅接受有明确操作系统映射的目标标识，避免凭字符串片段猜测平台。
func SupportedTarget(triple string) bool {
	return OSForTarget(triple) != ""
}

// DefaultHostForTarget 推导原生目标的默认工具主机。MSVC 是产物的 ABI，
// 工具仍在 Windows 主机上运行。
// WASI 矩阵行由调用方另行指定原生主机。
func DefaultHostForTarget(target string) string {
	if target == MSVCTarget {
		return WindowsTarget
	}
	return target
}

// OSForTarget 将程序二进制接口不同的同系统目标归到同一个 os 条件，未知目标返回空串。
func OSForTarget(triple string) string {
	switch triple {
	case WindowsTarget, MSVCTarget:
		return "windows"
	case LinuxTarget:
		return "linux"
	case WASITarget, WASIThreadsTarget:
		return "wasi"
	default:
		return ""
	}
}

// ArchForTarget 从目标平台取得 arch 条件，交叉编译时不能用当前进程的架构代替。
func ArchForTarget(triple string) string {
	switch triple {
	case WindowsTarget, MSVCTarget, LinuxTarget:
		return "x86_64"
	case WASITarget, WASIThreadsTarget:
		return "wasm32"
	default:
		return ""
	}
}

// MatchesTarget 用同一平台作为主机和目标，适合无需区分构建工具和最终产物的条件。
func MatchesTarget(when map[string]string, target string) bool {
	return MatchesConditions(when, target, target, nil)
}

// MatchesConditions 要求所有条件同时满足。保留键来自主机和当前依赖或动作的目标，
// 其余值从所选矩阵行读取。
func MatchesConditions(when map[string]string, host, target string, conditions map[string]string) bool {
	return MatchesFeatureConditions(when, host, target, conditions, nil)
}

// MatchesFeatureConditions 逐项匹配平台、自定义条件和本包特性。
// 为兼容旧矩阵，行内显式声明的 feature 优先于包的启用特性列表。
func MatchesFeatureConditions(when map[string]string, host, target string, conditions map[string]string, features []string) bool {
	for key, want := range when {
		var got string
		switch key {
		case "arch":
			got = ArchForTarget(target)
		case "os":
			got = OSForTarget(target)
		case "host":
			got = host
		case "target":
			got = target
		case "feature":
			var declared bool
			got, declared = conditions[key]
			if !declared && slices.Contains(features, want) {
				got = want
			}
		default:
			got = conditions[key]
		}
		if got == "" || got != want {
			return false
		}
	}
	return true
}

// CXXLevel 将标准名称转成可比较的年份，避免按字符串把 c++98 排在 c++20 后面。
// 未知写法返回 0。
func CXXLevel(edition string) int {
	switch edition {
	case "c++98":
		return 1998
	case "c++03":
		return 2003
	case "c++11":
		return 2011
	case "c++14":
		return 2014
	case "c++17":
		return 2017
	case "c++20":
		return 2020
	case "c++23":
		return 2023
	case "c++26":
		return 2026
	default:
		return 0
	}
}

// cpuName 只校验 CPU 名称的字符范围，具体微架构是否可用还取决于所选编译器和目标平台。
var cpuName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// validateProfile 校验配置中允许的运行库、优化和检测选项。空值留给默认配置补齐，
// 此处只检查声明本身，实际工具链的支持范围还需在构建时判断。
func validateProfile(p Profile) error {
	if p.CRT != "" && p.CRT != "MT" && p.CRT != "MD" && p.CRT != "MDd" {
		return fmt.Errorf("crt must be MT, MD or MDd")
	}
	if err := validateCompileOptions(p.CStandard, p.DebugInfo); err != nil {
		return err
	}
	if err := validateNativeOptions(p.CXXStandard, p.Optimization, p.Warnings); err != nil {
		return err
	}
	switch p.Linkage {
	case "", "static", "shared":
	default:
		return fmt.Errorf("linkage %q must be static or shared", p.Linkage)
	}
	switch p.CXXRuntime {
	case "", "auto", "static", "shared":
	default:
		return fmt.Errorf("cxx-runtime %q must be auto, static or shared", p.CXXRuntime)
	}
	if p.CPU != "" && !cpuName.MatchString(p.CPU) {
		return fmt.Errorf("invalid cpu %q", p.CPU)
	}
	if err := validateDefines("defines", p.Defines); err != nil {
		return err
	}
	if err := validateNames(p.Sanitize); err != nil {
		return fmt.Errorf("sanitize: %w", err)
	}
	for _, sanitizer := range p.Sanitize {
		if sanitizer != "address" && sanitizer != "undefined" {
			return fmt.Errorf("unsupported sanitizer %q (expected address or undefined)", sanitizer)
		}
	}
	switch p.LTO {
	case "", "none", "thin", "full":
	default:
		return fmt.Errorf("lto %q must be none, thin or full", p.LTO)
	}
	switch p.Strip {
	case "", "none", "debuginfo", "symbols":
	default:
		return fmt.Errorf("strip %q must be none, debuginfo or symbols", p.Strip)
	}
	return nil
}

// validateNativeOptions 统一检查目标与构建配置共用的 C++ 标准、优化等级和警告策略。
func validateNativeOptions(cxxStandard, optimization, warnings string) error {
	if cxxStandard != "" && CXXLevel(cxxStandard) == 0 {
		return fmt.Errorf("cxx-standard %q is unsupported", cxxStandard)
	}
	switch optimization {
	case "", "0", "1", "2", "3", "s", "z", "g":
	default:
		return fmt.Errorf("optimization %q is unsupported", optimization)
	}
	switch warnings {
	case "", "none", "default", "all", "extra", "pedantic":
	default:
		return fmt.Errorf("warnings %q must be none, default, all, extra or pedantic", warnings)
	}
	return nil
}

// validateCompileOptions 检查 C 标准及调试信息级别，旧版布尔值在解码时已转为字符串。
func validateCompileOptions(cStandard, debugInfo string) error {
	switch cStandard {
	case "", "c89", "c90", "c99", "c11", "c17", "c23":
	default:
		return fmt.Errorf("c-standard %q is unsupported", cStandard)
	}
	switch debugInfo {
	case "", "none", "line-tables", "full":
	default:
		return fmt.Errorf("debug-info %q must be none, line-tables or full", debugInfo)
	}
	return nil
}

// EffectiveProfile 校验并填充一份独立的生效配置。省略名称时选择 debug，
// 仅 debug 和 release 允许省略声明，其他名称必须能在清单中找到。
func EffectiveProfile(name string, profiles map[string]Profile) (Profile, error) {
	if name == "" {
		name = "debug"
	}
	p, found := profiles[name]
	if !found && name != "debug" && name != "release" {
		return Profile{}, fmt.Errorf("profile %q is not declared", name)
	}
	if err := validateProfile(p); err != nil {
		return Profile{}, fmt.Errorf("profile %q: %w", name, err)
	}
	if p.Optimization == "" {
		p.Optimization = "0"
		if name == "release" {
			p.Optimization = "2"
		}
	}
	if p.Linkage == "" {
		p.Linkage = "static"
	}
	if p.CXXRuntime == "" {
		p.CXXRuntime = "auto"
	}
	if p.CPU == "" {
		p.CPU = "baseline"
	}
	if p.DebugInfo == "" {
		p.DebugInfo = "none"
		if name == "debug" {
			p.DebugInfo = "full"
		}
	}
	// 显式开关优先。自定义配置没有约定的发布语义，按优化等级推断是否保留断言。
	if p.Assertions == nil {
		assertions := name == "debug" || name != "release" && (p.Optimization == "0" || p.Optimization == "g")
		p.Assertions = &assertions
	}
	p.Name = name
	return p, nil
}

// EffectiveWorkspaceProfile 按名称优先选取工作区的整份配置。
// 只有根未声明同名配置时才查成员，
// 避免把两个层级的字段拼成一份意料之外的配置。
func EffectiveWorkspaceProfile(name string, workspace, member map[string]Profile) (Profile, error) {
	name = cmp.Or(name, "debug")
	if _, ok := workspace[name]; ok {
		return EffectiveProfile(name, workspace)
	}
	return EffectiveProfile(name, member)
}

// PrivateDefines 合并配置和目标的私有宏。关闭断言时，
// 只有公开和私有宏都未指定 NDEBUG 才自动补入。
func (p Profile) PrivateDefines(private, public []string) []string {
	defines := make([]string, 0, len(p.Defines)+len(private))
	defines = append(defines, p.Defines...)
	defines = append(defines, private...)
	isNDEBUG := func(definition string) bool {
		name, _, _ := strings.Cut(definition, "=")
		return name == "NDEBUG"
	}
	if p.Assertions != nil && !*p.Assertions &&
		!slices.ContainsFunc(defines, isNDEBUG) && !slices.ContainsFunc(public, isNDEBUG) {
		defines = append(defines, "NDEBUG")
	}
	return defines
}

// TargetPlatformConditions 仅为条件分支补充缺省的 profile 和 linkage。
// 固定库类型决定默认链接方式，
// 显式选择始终优先。无需补充时直接返回原映射，调用方应只读使用。
func TargetPlatformConditions(selected map[string]string, target Target, profile Profile) map[string]string {
	_, hasProfile := selected["profile"]
	_, hasLinkage := selected["linkage"]
	if len(target.Platform) == 0 || hasProfile && hasLinkage {
		return selected
	}
	conditions := make(map[string]string, len(selected)+2)
	maps.Copy(conditions, selected)
	if !hasProfile {
		conditions["profile"] = cmp.Or(profile.Name, "debug")
	}
	if !hasLinkage {
		linkage := cmp.Or(profile.Linkage, "static")
		switch target.Kind {
		case "staticlib":
			linkage = "static"
		case "sharedlib":
			linkage = "shared"
		}
		conditions["linkage"] = linkage
	}
	return conditions
}
