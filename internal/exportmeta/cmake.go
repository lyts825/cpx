package exportmeta

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

func cmakeFiles(p Package) []output {
	var config strings.Builder
	fmt.Fprintf(&config, "# cpx consumer metadata for %s %s\n", p.Name, p.Version)
	deps := make(map[string]bool)
	for _, target := range p.Targets {
		for _, dep := range append(slices.Clone(target.Public), linkOnly(target)...) {
			if dep.Package != p.Name {
				deps[dep.Package] = true
			}
		}
	}
	if len(deps) != 0 {
		config.WriteString("include(CMakeFindDependencyMacro)\n")
		for _, dep := range slices.Sorted(maps.Keys(deps)) {
			fmt.Fprintf(&config, "find_dependency(%s CONFIG CONFIGS %sConfig.cmake PATHS \"${CMAKE_CURRENT_LIST_DIR}/../../..\" NO_DEFAULT_PATH)\n", dep, dep)
		}
	}
	config.WriteString("get_filename_component(_cpx_prefix \"${CMAKE_CURRENT_LIST_DIR}/../../..\" ABSOLUTE)\n")
	for _, target := range p.Targets {
		appendCMakeTarget(&config, p.Name, target)
	}
	fmt.Fprintf(&config, "foreach(_cpx_component IN LISTS %s_FIND_COMPONENTS)\n", p.Name)
	fmt.Fprintf(&config, "  if(NOT TARGET \"%s::${_cpx_component}\")\n", p.Name)
	fmt.Fprintf(&config, "    set(%s_${_cpx_component}_FOUND FALSE)\n", p.Name)
	fmt.Fprintf(&config, "    if(%s_FIND_REQUIRED_${_cpx_component})\n", p.Name)
	fmt.Fprintf(&config, "      set(%s_FOUND FALSE)\n", p.Name)
	fmt.Fprintf(&config, "      set(%s_NOT_FOUND_MESSAGE \"Package %s has no component '${_cpx_component}'\")\n", p.Name, p.Name)
	config.WriteString("    endif()\n  endif()\nendforeach()\nunset(_cpx_prefix)\nunset(_cpx_component)\n")

	version := cmakeVersion(p.Version)
	dir := path.Join("lib/cmake", p.Name)
	return []output{
		{path.Join(dir, p.Name+"Config.cmake"), []byte(config.String())},
		{path.Join(dir, p.Name+"ConfigVersion.cmake"), []byte(version)},
	}
}

func cmakeVersion(version string) string {
	var config strings.Builder
	fmt.Fprintf(&config, "set(PACKAGE_VERSION \"%s\")\n", version)
	config.WriteString("set(PACKAGE_VERSION_COMPATIBLE FALSE)\nset(PACKAGE_VERSION_EXACT FALSE)\n")
	base, _, _ := strings.Cut(version, "+")
	if !strings.Contains(base, "-") {
		fmt.Fprintf(&config, "if(PACKAGE_FIND_VERSION VERSION_EQUAL \"%s\")\n", base)
		config.WriteString("  set(PACKAGE_VERSION_COMPATIBLE TRUE)\n  set(PACKAGE_VERSION_EXACT TRUE)\nendif()\n")
	}
	return config.String()
}

var cmakeKind = map[string]string{"staticlib": "STATIC", "sharedlib": "SHARED", "header-only": "INTERFACE"}

func appendCMakeTarget(config *strings.Builder, pkg string, t Target) {
	name := Dependency{pkg, t.Name}.String()
	fmt.Fprintf(config, "if(TARGET %s)\n", name)
	fmt.Fprintf(config, "  get_target_property(_cpx_export_source %s _CPX_EXPORT_SOURCE)\n", name)
	config.WriteString("  if(NOT _cpx_export_source STREQUAL CMAKE_CURRENT_LIST_FILE)\n")
	fmt.Fprintf(config, "    message(FATAL_ERROR \"CONFLICT: imported target %s already exists\")\n", name)
	config.WriteString("  endif()\n  unset(_cpx_export_source)\nelse()\n")
	fmt.Fprintf(config, "  add_library(%s %s IMPORTED)\n", name, cmakeKind[t.Kind])
	fmt.Fprintf(config, "  set_property(TARGET %s PROPERTY _CPX_EXPORT_SOURCE \"${CMAKE_CURRENT_LIST_FILE}\")\n", name)
	if t.Library != "" {
		cmakeProperty(config, name, "IMPORTED_LOCATION", "\"${_cpx_prefix}/"+cmakeEscape(t.Library)+"\"")
	}
	if t.ImportLibrary != "" {
		cmakeProperty(config, name, "IMPORTED_IMPLIB", "\"${_cpx_prefix}/"+cmakeEscape(t.ImportLibrary)+"\"")
	}
	if t.Kind == "staticlib" && t.CXX {
		cmakeProperty(config, name, "IMPORTED_LINK_INTERFACE_LANGUAGES", "CXX")
	}
	for _, dir := range t.IncludeDirs {
		cmakeProperty(config, name, "INTERFACE_INCLUDE_DIRECTORIES", "\"${_cpx_prefix}/"+cmakeEscape(dir)+"\"")
	}
	for _, def := range t.Defines {
		cmakeProperty(config, name, "INTERFACE_COMPILE_DEFINITIONS", "\""+cmakeEscape(def)+"\"")
	}
	if t.CXXStandard != 0 {
		cmakeProperty(config, name, "INTERFACE_COMPILE_FEATURES", fmt.Sprintf("cxx_std_%d", cmakeStandard(t)))
	}
	for _, dep := range t.Public {
		cmakeProperty(config, name, "INTERFACE_LINK_LIBRARIES", dep.String())
	}
	for _, dep := range linkOnly(t) {
		cmakeProperty(config, name, "INTERFACE_LINK_LIBRARIES", `"$<LINK_ONLY:`+dep.String()+`>"`)
	}
	if t.Kind != "sharedlib" {
		for _, lib := range t.SystemLibraries {
			cmakeProperty(config, name, "INTERFACE_LINK_LIBRARIES", lib)
		}
		for _, framework := range t.Frameworks {
			cmakeProperty(config, name, "INTERFACE_LINK_LIBRARIES", `"-Wl,-framework,`+framework+`"`)
		}
	}
	config.WriteString("endif()\n")
	fmt.Fprintf(config, "set(%s_%s_FOUND TRUE)\n", pkg, t.Name)
}

func cmakeProperty(config *strings.Builder, target, property, value string) {
	fmt.Fprintf(config, "  set_property(TARGET %s APPEND PROPERTY %s %s)\n", target, property, value)
}

var cmakeEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`)

func cmakeEscape(s string) string { return cmakeEscaper.Replace(s) }
