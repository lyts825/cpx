package build

import (
	"cmp"
	"kaede/internal/model"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// msvcCompileRuntime 将配置中的 CRT 选择转换为编译驱动使用的运行库名称，
// 区分动态调试版与发布版。
func msvcCompileRuntime(profile model.Profile) string {
	switch profile.CRT {
	case "MD":
		return "dll"
	case "MDd":
		return "dll_dbg"
	default:
		return "static"
	}
}

// msvcLinkArguments 组装 x64 链接命令，限定 VC 和 SDK 库目录。共享库同时指定导入库，
// 整库选项仅作用于对应输入。
func msvcLinkArguments(opt Options, p *plan, u *unit, output, implib string, inputs []linkInput, libraries []string, canonical bool) (string, []string) {
	args := []string{"/nologo", "/Brepro", "/machine:x64", "/out:" + output}
	for _, directory := range []string{"vc/lib", "sdk/lib/ucrt", "sdk/lib/um"} {
		args = append(args, "/libpath:"+filepath.Join(opt.Tools.Root, filepath.FromSlash(directory)))
	}
	if u.kind == "sharedlib" {
		args = append(args, "/dll", "/implib:"+implib)
	}
	subsystem := cmp.Or(u.subsystem, "console")
	args = append(args, "/subsystem:"+subsystem, "/defaultlib:kernel32.lib")
	if p.profile.GCSections != nil {
		if *p.profile.GCSections {
			args = append(args, "/opt:ref")
		} else {
			args = append(args, "/opt:noref")
		}
	}
	for _, input := range inputs {
		file := input.Path
		if canonical && input.LogicalPath != "" {
			file = input.LogicalPath
		}
		if input.wholeArchive {
			file = "/wholearchive:" + file
		}
		args = append(args, file)
	}
	return opt.Tools.Linker, append(args, libraries...)
}

// selectMSVCRuntime 按 CRT 推导 C++ 运行库模式，
// 拒绝未提供的运行时资源及共享 C++ 组件与静态 CRT 的组合。
func selectMSVCRuntime(p *plan) error {
	if len(p.profile.Sanitize) != 0 || p.profile.LTO == "thin" || p.profile.LTO == "full" {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: MSVC sanitizer and LTO runtime support is unavailable")
	}
	p.profile.CRT = cmp.Or(p.profile.CRT, "MT")
	p.runtime = "shared"
	if p.profile.CRT == "MT" {
		p.runtime = "static"
	}
	if value := p.profile.CXXRuntime; value != "" && value != "auto" && value != p.runtime {
		return fmt.Errorf("RUNTIME_ABI_CONFLICT: CRT %s is incompatible with cxx-runtime %s", p.profile.CRT, value)
	}
	if p.shared && p.useCXX && p.runtime == "static" {
		return fmt.Errorf("RUNTIME_ABI_CONFLICT: MSVC shared C++ components require MD or MDd")
	}
	if !p.useCXX {
		p.runtime = "c-only"
	}
	return nil
}

// msvcSystemLibrary 按约定顺序在 SDK 和 VC 目录中查找普通导入库文件，
// 缺失时不回退到宿主全局目录。
func msvcSystemLibrary(root, name string) (string, error) {
	for _, dir := range []string{"sdk/lib/um", "sdk/lib/ucrt", "vc/lib"} {
		filename := filepath.Join(root, filepath.FromSlash(dir), strings.ToLower(name)+".lib")
		if info, err := os.Lstat(filename); err == nil && info.Mode().IsRegular() {
			return filename, nil
		}
	}
	return "", fmt.Errorf("TARGET_RESOURCE_MISSING: MSVC has no import library for %s", name)
}
