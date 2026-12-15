package model

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"cpx/internal/platform"
)

const (
	WindowsTarget     = platform.WindowsTarget
	MSVCTarget        = platform.MSVCTarget
	LinuxTarget       = platform.LinuxTarget
	WASITarget        = platform.WASITarget
	WASIThreadsTarget = platform.WASIThreadsTarget
)

func HostTarget() string {
	return platform.HostTarget()
}

func IsWASI(target string) bool { return platform.IsWASI(target) }

func SupportedTarget(triple string) bool {
	return OSForTarget(triple) != ""
}

func DefaultHostForTarget(target string) string {
	if target == MSVCTarget {
		return WindowsTarget
	}
	return target
}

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

func MatchesTarget(when map[string]string, target string) bool {
	return MatchesConditions(when, target, target, nil)
}

// MatchesConditions evaluates a conjunction. Reserved keys are provided by the
// selected host and the target of the dependency or action being evaluated.
func MatchesConditions(when map[string]string, host, target string, conditions map[string]string) bool {
	return MatchesFeatureConditions(when, host, target, conditions, nil)
}

// MatchesFeatureConditions uses the current package's enabled features unless
// the matrix row already supplies an explicit legacy feature condition.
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

// CXXLevel returns a chronologically ordered year for a standard spelling.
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

var cpuName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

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
	if p.Assertions == nil {
		assertions := name == "debug" || name != "release" && (p.Optimization == "0" || p.Optimization == "g")
		p.Assertions = &assertions
	}
	p.Name = name
	return p, nil
}

// EffectiveWorkspaceProfile gives a workspace profile precedence over a member profile.
func EffectiveWorkspaceProfile(name string, workspace, member map[string]Profile) (Profile, error) {
	name = cmp.Or(name, "debug")
	if _, ok := workspace[name]; ok {
		return EffectiveProfile(name, workspace)
	}
	return EffectiveProfile(name, member)
}

// PrivateDefines applies the profile to target and platform definitions.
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

// TargetPlatformConditions supplies build defaults for conditional target settings.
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
