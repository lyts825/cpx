package env

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/sdkglue"
)

// writeGlue 在环境的 lib 目录生成工具链入口和组件适配文件，
// 共用 SDK 的别名、版本和依赖处理规则。
func writeGlue(root string, m envshim.Metadata, install envshim.Installation) error {
	write := func(name, text string) error {
		return platform.WriteFile(filepath.Join(root, "lib", filepath.FromSlash(name)), []byte(text), 0o644)
	}
	if err := write("cmake/cpx-toolchain.cmake", cmakeToolchain(m)); err != nil {
		return err
	}
	return sdkglue.Generate(install.Components, write)
}

// cmakeToolchain 生成 CMake 工具链文件，从脚本所在目录定位当前环境，
// 设置编译器、包查找路径及目标运行库选项。
func cmakeToolchain(m envshim.Metadata) string {
	var b strings.Builder
	b.WriteString("get_filename_component(_cpx_env \"${CMAKE_CURRENT_LIST_DIR}/../..\" ABSOLUTE)\n")
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
		b.WriteString("if(CMAKE_GENERATOR MATCHES \"Visual Studio\")\n  message(FATAL_ERROR \"cpx 环境请使用 Ninja 或 MinGW Makefiles\")\nendif()\n")
	}
	for _, item := range []struct{ variable, program string }{
		{"CMAKE_C_COMPILER", "cc"}, {"CMAKE_CXX_COMPILER", "c++"}, {"CMAKE_AR", "ar"},
		{"CMAKE_RANLIB", "ranlib"}, {"PKG_CONFIG_EXECUTABLE", "pkg-config"},
	} {
		fmt.Fprintf(&b, "set(%s \"${_cpx_env}/bin/%s%s\" CACHE FILEPATH \"cpx environment\")\n", item.variable, item.program, suffix)
	}
	b.WriteString("list(PREPEND CMAKE_PREFIX_PATH \"${_cpx_env}\")\nset(CMAKE_FIND_PACKAGE_PREFER_CONFIG ON)\n")
	if m.Isolation == "strict" {
		b.WriteString("set(ENV{PKG_CONFIG_LIBDIR} \"${_cpx_env}/lib/pkgconfig\")\nunset(ENV{PKG_CONFIG_PATH})\n")
	}
	if m.Target == model.MSVCTarget {
		b.WriteString("set(CMAKE_RC_COMPILER \"${_cpx_env}/bin/rc.exe\" CACHE FILEPATH \"cpx environment\")\nset(CMAKE_MT \"${_cpx_env}/bin/mt.exe\" CACHE FILEPATH \"cpx environment\")\n")
		value := map[string]string{"MT": "MultiThreaded", "MD": "MultiThreadedDLL", "MDd": "MultiThreadedDebugDLL"}[m.CRT]
		fmt.Fprintf(&b, "set(CMAKE_MSVC_RUNTIME_LIBRARY %q)\n", value)
		b.WriteString("set(CMAKE_C_COMPILER_TARGET x86_64-pc-windows-msvc)\nset(CMAKE_CXX_COMPILER_TARGET x86_64-pc-windows-msvc)\n")
	}
	// WASI 交叉编译使用静态库试编译，在此结束以免追加仅适用于宿主的动态装载设置。
	if model.IsWASI(m.Target) {
		b.WriteString("set(CMAKE_SYSTEM_NAME Generic)\nset(CMAKE_SYSTEM_PROCESSOR wasm32)\nset(CMAKE_TRY_COMPILE_TARGET_TYPE STATIC_LIBRARY)\nset(CMAKE_EXECUTABLE_SUFFIX_C .wasm)\nset(CMAKE_EXECUTABLE_SUFFIX_CXX .wasm)\n")
		return b.String()
	}
	if runtime.GOOS != "windows" {
		b.WriteString("list(APPEND CMAKE_BUILD_RPATH \"${_cpx_env}/lib\")\n")
	}
	if m.Toolchain.Flavor == "zig" {
		// 较新的 CMake 把驱动识别为 Clang 后会请求链接依赖文件，
		// Zig 0.14 的链接驱动无法接收该参数。
		b.WriteString("set(CMAKE_LINK_DEPENDS_USE_LINKER FALSE)\n")
	}
	if runtime.GOOS == "linux" && m.CXXRuntime == "shared" {
		b.WriteString("if(EXISTS \"${_cpx_env}/lib/libcpx-cxx.so\")\n  foreach(_type EXE SHARED)\n    string(APPEND CMAKE_${_type}_LINKER_FLAGS_INIT \" -nostdlib++ \\\"${_cpx_env}/lib/libcpx-cxx.so\\\"\")\n  endforeach()\nendif()\n")
	}
	if m.Target == model.WindowsTarget && m.CXXRuntime == "static" {
		b.WriteString("string(APPEND CMAKE_CXX_FLAGS_INIT \" -static -Wno-unused-command-line-argument\")\nstring(APPEND CMAKE_EXE_LINKER_FLAGS_INIT \" -static\")\n")
	}
	fmt.Fprintf(&b, "string(TOLOWER \"${CMAKE_BUILD_TYPE}\" _cpx_type)\nif(_cpx_type AND NOT _cpx_type STREQUAL %q)\n  message(WARNING \"CMAKE_BUILD_TYPE 与 cpx 环境配置不同\")\nendif()\n", strings.ToLower(m.Profile))
	return b.String()
}
