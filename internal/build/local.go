package build

import (
	"cmp"
	"fmt"
	"slices"

	"cpx/internal/toolchain"
)

func validateLocalPlan(t *toolchain.Tools, p *plan) error {
	if !t.HostGNU() && !t.CL() {
		return nil
	}
	if t.GCC() && p.profile.LTO == "thin" {
		return fmt.Errorf("TARGET_UNSUPPORTED: GCC 不支持 ThinLTO")
	}
	if t.CL() && p.profile.CPU != "" && p.profile.CPU != "baseline" {
		return fmt.Errorf("TARGET_UNSUPPORTED: cl.exe 暂不支持自定义 CPU 参数")
	}
	for _, u := range p.units {
		if u.cABI != nil {
			return fmt.Errorf("TARGET_UNSUPPORTED: %s 的 C ABI 校验需要受管 Clang 工具链", u.key)
		}
		for _, src := range u.sources {
			if moduleExtension(src) {
				return fmt.Errorf("MODULE_UNSUPPORTED: %s 的模块接口需要受管 Clang 工具链", src)
			}
			lang := sourceLanguage(src)
			if t.CL() && lang != "c" && lang != "c++" {
				return fmt.Errorf("TARGET_UNSUPPORTED: cl.exe 不支持汇编源文件 %s", src)
			}
		}
	}
	return nil
}

// Keep the driver's language, runtime, diagnostics and include arguments
// identical in the native action and in compile_commands.json.
func clCompileFlags(opt Options, p *plan, u *unit, source, language string) []string {
	// Search project and dependency headers before the VC and SDK headers.
	defaults := opt.Tools.CCArgs
	includes := slices.Index(defaults, "/I")
	if includes < 0 {
		includes = len(defaults)
	}
	args := slices.Clone(defaults[:includes])
	args = append(args, "/"+cmp.Or(p.profile.CRT, "MT"))
	if language == "c++" {
		args = append(args, "/TP")
		switch u.standard {
		case "c++17", "c++20":
			args = append(args, "/std:"+u.standard)
		case "c++23", "c++26":
			args = append(args, "/std:c++latest")
		default:
			args = append(args, "/std:c++14")
		}
		if u.exceptions == nil || *u.exceptions {
			args = append(args, "/EHsc")
		} else {
			args = append(args, "/EHs-c-", "/D_HAS_EXCEPTIONS=0")
		}
		if u.rtti != nil && !*u.rtti {
			args = append(args, "/GR-")
		}
	} else {
		args = append(args, "/TC")
		switch u.cStandard {
		case "c11", "c17":
			args = append(args, "/std:"+u.cStandard)
		case "c23":
			args = append(args, "/std:clatest")
		}
	}
	switch cmp.Or(u.optimization, p.profile.Optimization) {
	case "", "0", "g":
		args = append(args, "/Od")
	case "s", "z", "1":
		args = append(args, "/O1")
	default:
		args = append(args, "/O2")
	}
	if u.debugInfo != "" && u.debugInfo != "none" {
		args = append(args, "/Z7")
	}
	switch u.warnings {
	case "none":
		args = append(args, "/w")
	case "all":
		args = append(args, "/W3")
	case "extra", "pedantic":
		args = append(args, "/W4")
	}
	if u.warningsAsErrors != nil && *u.warningsAsErrors {
		args = append(args, "/WX")
	}
	inputs, synthetic := sourceInterface(u, source)
	if synthetic {
		args = append(args, "/I", u.dir)
	}
	for _, dir := range append(inputs.local, inputs.system...) {
		args = append(args, "/I", dir)
	}
	args = append(args, defaults[includes:]...)
	for _, def := range inputs.defines {
		args = append(args, "/D"+def)
	}
	return args
}

func clFlags(flags []string) bool { return len(flags) > 0 && flags[0] == "/nologo" }

func syntaxOnlyFlag(t *toolchain.Tools) string {
	if t.CL() {
		return "/Zs"
	}
	return "-fsyntax-only"
}
