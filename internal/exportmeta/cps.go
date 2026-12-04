package exportmeta

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
)

type cpsPackage struct {
	Schema       string                    `json:"cps_version"`
	Name         string                    `json:"name"`
	Version      string                    `json:"version"`
	CPSPath      string                    `json:"cps_path"`
	Description  string                    `json:"description,omitempty"`
	License      string                    `json:"license,omitempty"`
	Components   map[string]cpsComponent   `json:"components"`
	Requirements map[string]cpsRequirement `json:"requires,omitempty"`
}

type cpsRequirement struct {
	Components []string `json:"components"`
}

type cpsComponent struct {
	Type            string                        `json:"type"`
	Location        string                        `json:"location,omitempty"`
	LinkLocation    string                        `json:"link_location,omitempty"`
	Includes        []string                      `json:"includes,omitempty"`
	Definitions     map[string]map[string]*string `json:"definitions,omitempty"`
	CompileFeatures []string                      `json:"compile_features,omitempty"`
	LinkLanguages   []string                      `json:"link_languages,omitempty"`
	Requires        []string                      `json:"requires,omitempty"`
	LinkRequires    []string                      `json:"link_requires,omitempty"`
	LinkLibraries   []string                      `json:"link_libraries,omitempty"`
}

var cpsKind = map[string]string{"staticlib": "archive", "sharedlib": "dylib", "header-only": "interface"}

func cpsFile(p Package) (output, error) {
	dir := path.Join("share/cps", p.Name)
	metadata := cpsPackage{
		Schema: "0.14.0", Name: p.Name, Version: p.Version, CPSPath: "@prefix@/" + dir,
		Description: p.Description, License: p.License,
		Components: make(map[string]cpsComponent), Requirements: make(map[string]cpsRequirement),
	}
	for _, target := range p.Targets {
		component := cpsComponent{Type: cpsKind[target.Kind]}
		if target.Library != "" {
			component.Location = "@prefix@/" + target.Library
		}
		if target.ImportLibrary != "" {
			component.LinkLocation = "@prefix@/" + target.ImportLibrary
		}
		for _, dir := range target.IncludeDirs {
			component.Includes = append(component.Includes, "@prefix@/"+dir)
		}
		if len(target.Defines) > 0 {
			defs := make(map[string]*string)
			for _, definition := range target.Defines {
				name, value, assigned := strings.Cut(definition, "=")
				defs[name] = nil
				if assigned {
					defs[name] = &value
				}
			}
			component.Definitions = map[string]map[string]*string{"*": defs}
		}
		if target.CXXStandard != 0 {
			component.CompileFeatures = []string{fmt.Sprintf("c++%d", cmakeStandard(target))}
		}
		if target.Kind == "staticlib" && target.CXX {
			component.LinkLanguages = []string{"cpp"}
		}
		for _, dep := range target.Public {
			component.Requires = append(component.Requires, metadata.componentRef(dep))
		}
		for _, dep := range linkOnly(target) {
			component.LinkRequires = append(component.LinkRequires, metadata.componentRef(dep))
		}
		if target.Kind != "sharedlib" {
			component.LinkLibraries = slices.Clone(target.SystemLibraries)
			for _, framework := range target.Frameworks {
				component.LinkLibraries = append(component.LinkLibraries, "-Wl,-framework,"+framework)
			}
		}
		metadata.Components[target.Name] = component
	}
	for pkg, requirement := range metadata.Requirements {
		slices.Sort(requirement.Components)
		requirement.Components = slices.Compact(requirement.Components)
		metadata.Requirements[pkg] = requirement
	}
	data, err := json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		return output{}, err
	}
	return output{path.Join(dir, p.Name+".cps"), append(data, '\n')}, nil
}

func (p *cpsPackage) componentRef(dep Dependency) string {
	if dep.Package == p.Name {
		return ":" + dep.Target
	}
	requirement := p.Requirements[dep.Package]
	requirement.Components = append(requirement.Components, dep.Target)
	p.Requirements[dep.Package] = requirement
	return dep.Package + ":" + dep.Target
}
