package env

import (
	"cmp"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"cpx/internal/envshim"
	"cpx/internal/platform"
)

func writeGlue(root string, m envshim.Metadata, install envshim.Installation) error {
	write := func(name, text string) error {
		return platform.WriteFile(filepath.Join(root, "lib", filepath.FromSlash(name)), []byte(text), 0o644)
	}
	if err := write("cmake/cpx-toolchain.cmake", cmakeToolchain(m)); err != nil {
		return err
	}
	names := make(map[string]string)
	counts := make(map[string]int)
	targetCounts := make(map[string]int)
	for _, c := range install.Components {
		counts[c.Package]++
		targetCounts[c.Interface.Name]++
	}
	for _, c := range install.Components {
		name := c.Package
		if counts[c.Package] != 1 && c.Interface.Name != name {
			name += "-" + c.Interface.Name
		}
		names[c.ID()] = name
	}
	claimed := make(map[string]bool)
	configs := make(map[string]*strings.Builder)
	versions := make(map[string]string)
	for _, name := range names {
		if claimed[strings.ToLower(name)] {
			return fmt.Errorf("ENV_CORRUPT: pkg-config 文件名冲突 %s", name)
		}
		claimed[strings.ToLower(name)] = true
	}
	for _, c := range install.Components {
		name := names[c.ID()]
		if err := write("pkgconfig/"+name+".pc", pcText(c, names)); err != nil {
			return err
		}
		aliases := []string{}
		if targetCounts[c.Interface.Name] == 1 {
			aliases = append(aliases, c.Interface.Name)
		}
		if counts[c.Package] == 1 || c.Package == c.Interface.Name {
			aliases = append(aliases, map[string]string{"zstd": "libzstd", "cjson": "libcjson", "nlohmann-json": "nlohmann_json"}[c.Package])
		}
		for _, alias := range aliases {
			if alias != "" && !claimed[strings.ToLower(alias)] {
				if err := write("pkgconfig/"+alias+".pc", pcText(c, names)); err != nil {
					return err
				}
				claimed[strings.ToLower(alias)] = true
			}
		}
		pkg, aliases := cmakeAliases(c, counts[c.Package])
		b := configs[pkg]
		if b == nil {
			b = new(strings.Builder)
			b.WriteString("find_package(cpx CONFIG REQUIRED NO_DEFAULT_PATH PATHS \"${CMAKE_CURRENT_LIST_DIR}/../cpx\")\n")
			configs[pkg] = b
			versions[pkg] = c.Version
		}
		target := "cpx::" + c.Package + "::" + c.Interface.Name
		for _, alias := range aliases {
			fmt.Fprintf(b, "if(NOT TARGET %s)\n  add_library(%s ALIAS %s)\nendif()\n", alias, alias, target)
		}
		if pkg == "ZLIB" && slices.Contains(aliases, "ZLIB::ZLIB") {
			fmt.Fprintf(b, "set(ZLIB_FOUND TRUE)\nset(ZLIB_LIBRARIES ZLIB::ZLIB)\nset(ZLIB_VERSION_STRING %q)\nget_target_property(ZLIB_INCLUDE_DIRS ZLIB::ZLIB INTERFACE_INCLUDE_DIRECTORIES)\n", c.Version)
		}
	}
	for pkg, cfg := range configs {
		if err := write("cmake/"+pkg+"/"+pkg+"Config.cmake", cfg.String()); err != nil {
			return err
		}
		version := fmt.Sprintf(`set(PACKAGE_VERSION %q)
if(PACKAGE_FIND_VERSION VERSION_EQUAL PACKAGE_VERSION)
  set(PACKAGE_VERSION_EXACT TRUE)
endif()
if(NOT PACKAGE_FIND_VERSION VERSION_GREATER PACKAGE_VERSION)
  set(PACKAGE_VERSION_COMPATIBLE TRUE)
endif()
`, versions[pkg])
		if err := write("cmake/"+pkg+"/"+pkg+"ConfigVersion.cmake", version); err != nil {
			return err
		}
	}
	return nil
}

func cmakeAliases(c envshim.Component, count int) (pkg string, names []string) {
	switch c.Package {
	case "fmt":
		return "fmt", []string{"fmt::" + c.Interface.Name}
	case "nlohmann-json":
		return "nlohmann_json", []string{"nlohmann_json::nlohmann_json"}
	case "zlib":
		return "ZLIB", []string{"ZLIB::ZLIB"}
	case "zstd":
		suffix := "_static"
		if c.Interface.Kind == "sharedlib" {
			suffix = "_shared"
		}
		return "zstd", []string{"zstd::libzstd", "zstd::libzstd" + suffix}
	case "cjson":
		return "cJSON", []string{"cjson", "cJSON::cJSON"}
	}
	return c.Package, []string{c.Package + "::" + c.Interface.Name}
}

func pcText(c envshim.Component, names map[string]string) string {
	i := c.Interface
	var public, private, cflags, privateLibs []string
	for _, edge := range i.Public {
		public = append(public, names[edge.ID()])
	}
	if i.Kind != "sharedlib" {
		for _, edge := range i.Private {
			private = append(private, names[edge.ID()])
		}
	}
	for _, dir := range i.IncludeDirs {
		cflags = append(cflags, `-I"${prefix}/`+dir+`"`)
	}
	for _, define := range i.Defines {
		cflags = append(cflags, fmt.Sprintf("%q", "-D"+define))
	}
	for _, lib := range i.SystemLibraries {
		privateLibs = append(privateLibs, "-l"+lib)
	}
	for _, framework := range i.Frameworks {
		privateLibs = append(privateLibs, "-framework", framework)
	}
	lib := ""
	if file := cmp.Or(i.ImportLibrary, i.Library); file != "" {
		lib = `"${prefix}/` + file + `"`
	}
	return fmt.Sprintf("prefix=${pcfiledir}/../..\nName: %s\nDescription: cpx %s\nVersion: %s\nRequires: %s\nRequires.private: %s\nCflags: %s\nLibs: %s\nLibs.private: %s\n",
		c.Package, c.ID(), c.Version, strings.Join(public, " "), strings.Join(private, " "),
		strings.Join(cflags, " "), lib, strings.Join(privateLibs, " "))
}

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
	if runtime.GOOS != "windows" {
		b.WriteString("list(APPEND CMAKE_BUILD_RPATH \"${_cpx_env}/lib\")\n")
	}
	if m.Toolchain.Flavor == "zig" {
		// Zig 0.14's linker driver rejects the dependency-file argument
		// emitted by recent CMake when it identifies the driver as Clang.
		b.WriteString("set(CMAKE_LINK_DEPENDS_USE_LINKER FALSE)\n")
	}
	if runtime.GOOS == "linux" && m.CXXRuntime == "shared" {
		b.WriteString("if(EXISTS \"${_cpx_env}/lib/libcpx-cxx.so\")\n  foreach(_type EXE SHARED)\n    string(APPEND CMAKE_${_type}_LINKER_FLAGS_INIT \" -nostdlib++ \\\"${_cpx_env}/lib/libcpx-cxx.so\\\"\")\n  endforeach()\nendif()\n")
	}
	if runtime.GOOS == "windows" && m.CXXRuntime == "static" {
		b.WriteString("string(APPEND CMAKE_CXX_FLAGS_INIT \" -static -Wno-unused-command-line-argument\")\nstring(APPEND CMAKE_EXE_LINKER_FLAGS_INIT \" -static\")\n")
	}
	fmt.Fprintf(&b, "string(TOLOWER \"${CMAKE_BUILD_TYPE}\" _cpx_type)\nif(_cpx_type AND NOT _cpx_type STREQUAL %q)\n  message(WARNING \"CMAKE_BUILD_TYPE 与 cpx 环境配置不同\")\nendif()\n", strings.ToLower(m.Profile))
	return b.String()
}
