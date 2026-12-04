package exportmeta

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

func pkgConfigFiles(view *installView, p Package) []output {
	var outputs []output
	var moduleNames []string
	for _, target := range p.Targets {
		id := Dependency{p.Name, target.Name}
		name := view.pcNames[id]
		moduleNames = append(moduleNames, name)
		var pc strings.Builder
		pc.WriteString("prefix=${pcfiledir}/../..\n")
		if target.CXXStandard != 0 {
			fmt.Fprintf(&pc, "cxx_standard=c++%02d\n", target.CXXStandard)
		}
		description := p.Description
		if description == "" {
			description = id.String()
		}
		fmt.Fprintf(&pc, "\nName: %s\nDescription: %s\nVersion: %s\n", name, pcDescription(description), p.Version)
		var requires []string
		for _, dep := range target.Public {
			requires = append(requires, view.pcNames[dep])
		}
		pcField(&pc, "Requires", requires)
		var libs []string
		if location := linkerFile(target); location != "" {
			libs = append(libs, "${prefix}/"+pcToken(location))
		}
		if target.Kind == "header-only" {
			libs = append(libs, pcSystemLibraries(target)...)
		}
		pcField(&pc, "Libs", libs)
		if target.Kind == "staticlib" {
			pcField(&pc, "Libs.private", view.privateLinkFlags(target))
		}
		var cflags []string
		for _, dir := range target.IncludeDirs {
			cflags = append(cflags, "-I${prefix}/"+pcToken(dir))
		}
		for _, def := range target.Defines {
			cflags = append(cflags, pcToken("-D"+def))
		}
		pcField(&pc, "Cflags", cflags)
		outputs = append(outputs, output{path.Join("lib/pkgconfig", name+".pc"), []byte(pc.String())})
	}
	if !slices.Contains(moduleNames, p.Name) {
		description := p.Description
		if description == "" {
			description = p.Name
		}
		var pc strings.Builder
		fmt.Fprintf(&pc, "Name: %s\nDescription: %s\nVersion: %s\n", p.Name, pcDescription(description), p.Version)
		pcField(&pc, "Requires", moduleNames)
		outputs = append(outputs, output{path.Join("lib/pkgconfig", p.Name+".pc"), []byte(pc.String())})
	}
	return outputs
}

func (v *installView) privateLinkFlags(target Target) []string {
	// Requires.private can add a dependency's Cflags to consumers. Record the
	// actual link artifacts instead, in dependent-before-provider order.
	var providers []Dependency
	seen := make(map[Dependency]bool)
	var visit func(Dependency)
	visit = func(dep Dependency) {
		if seen[dep] {
			return
		}
		seen[dep] = true
		t := v.targets[dep]
		children := append(slices.Clone(t.Public), linkOnly(t)...)
		for i := len(children) - 1; i >= 0; i-- {
			visit(children[i])
		}
		providers = append(providers, dep)
	}
	private := linkOnly(target)
	for i := len(private) - 1; i >= 0; i-- {
		visit(private[i])
	}
	var flags []string
	for i := len(providers) - 1; i >= 0; i-- {
		t := v.targets[providers[i]]
		if location := linkerFile(t); location != "" {
			flags = append(flags, "${prefix}/"+pcToken(location))
		}
	}
	for i := len(providers) - 1; i >= 0; i-- {
		flags = append(flags, pcSystemLibraries(v.targets[providers[i]])...)
	}
	return append(flags, pcSystemLibraries(target)...)
}

func pcSystemLibraries(target Target) []string {
	var flags []string
	if target.Kind != "sharedlib" {
		for _, lib := range target.SystemLibraries {
			flags = append(flags, "-l"+lib)
		}
		for _, framework := range target.Frameworks {
			flags = append(flags, "-Wl,-framework,"+framework)
		}
	}
	return flags
}

func pcField(pc *strings.Builder, name string, values []string) {
	if len(values) != 0 {
		fmt.Fprintf(pc, "%s: %s\n", name, strings.Join(values, " "))
	}
}

var pcEscaper = strings.NewReplacer(`\`, `\\`, ` `, `\ `, `"`, `\"`, `'`, `\'`)

func pcToken(s string) string {
	// Implementations escape pcfiledir during expansion. Quote individual
	// characters in metadata values so that expansion keeps its own escaping.
	return pcEscaper.Replace(s)
}

func pcDescription(s string) string {
	return strings.ReplaceAll(s, `\`, `\\`)
}
