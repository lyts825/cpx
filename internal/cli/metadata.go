package cli

import (
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/build"
	"cpx/internal/model"
)

type metadataResult struct {
	SchemaVersion int               `json:"schema_version"`
	Workspace     metadataWorkspace `json:"workspace"`
	Graphs        []metadataGraph   `json:"graphs"`
}

type metadataWorkspace struct {
	Root    string   `json:"root"`
	Members []string `json:"members"`
}

type metadataGraph struct {
	treeGraphResult
	Profile  string            `json:"profile"`
	Packages []metadataPackage `json:"packages"`
}

type metadataPackage struct {
	ID                 string            `json:"id"`
	PairedDependencies map[string]string `json:"paired_dependencies,omitempty"`
	Directory          string            `json:"directory,omitempty"`
	WorkspaceMember    bool              `json:"workspace_member"`
	DeclaredFeatures   []string          `json:"declared_features"`
	Targets            []metadataTarget  `json:"targets"`
	Prebuilt           metadataPrebuilt  `json:"prebuilt"`
}

type metadataTarget struct {
	Name            string              `json:"name"`
	Kind            string              `json:"kind"`
	PublicIncludes  []string            `json:"public_includes"`
	PrivateIncludes []string            `json:"private_includes"`
	PublicDefines   []string            `json:"public_defines"`
	PrivateDefines  []string            `json:"private_defines"`
	CXXStandard     string              `json:"cxx_standard,omitempty"`
	Output          string              `json:"output,omitempty"`
	Library         string              `json:"library,omitempty"`
	ImportLibrary   string              `json:"import_library,omitempty"`
	RuntimeFiles    []string            `json:"runtime_files,omitempty"`
	Export          *model.TargetExport `json:"export,omitempty"`
}

type metadataPrebuilt struct {
	Status string `json:"status"`
	Root   string `json:"root,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

func printMetadata(out io.Writer, root, profileName string, graphs []model.Graph) error {
	report := metadataResult{SchemaVersion: 1,
		Workspace: metadataWorkspace{Root: root, Members: []string{}},
		Graphs:    []metadataGraph{}}
	manifest, err := model.LoadManifest(root)
	if err != nil {
		return err
	}
	report.Workspace.Members = append(report.Workspace.Members, manifest.Workspace.Members...)
	for _, graph := range orderedTrees(graphs) {
		profiles := graph.Nodes[graph.Root].Manifest.Profiles
		if _, ok := manifest.Profiles[profileName]; ok {
			profiles = manifest.Profiles
		}
		profile, err := model.EffectiveProfile(profileName, profiles)
		if err != nil {
			return err
		}
		result := metadataGraph{treeGraphResult: treeGraph(graph), Profile: profile.Name, Packages: []metadataPackage{}}
		err = walkTreeWithDepth(graph, treeOptions{}, func(id, _ string, node *model.Node, repeated bool, edges []model.Edge) {
			if repeated {
				return
			}
			entry := treeNode(id, node)
			for _, edge := range edges {
				entry.Dependencies = append(entry.Dependencies, treeEdge("", edge))
			}
			result.Nodes = append(result.Nodes, entry)
			pkg := metadataPackage{ID: id, PairedDependencies: node.Manifest.PairedDependencies, Directory: node.Dir, WorkspaceMember: node.WorkspaceMember,
				DeclaredFeatures: append([]string{}, slices.Sorted(maps.Keys(node.Manifest.Features))...),
				Targets:          []metadataTarget{}, Prebuilt: metadataPrebuilt{Status: "source"}}
			if node.Prebuilt != nil {
				pkg.Prebuilt = metadataPrebuilt{Status: "selected", Root: node.Prebuilt.Root, SHA256: node.Prebuilt.SHA256}
			} else if node.Manifest.Build.Driver == "prebuilt" || len(node.Manifest.Artifacts) != 0 {
				pkg.Prebuilt.Status = "available"
			}
			for _, target := range node.Manifest.Targets {
				if model.MatchesFeatureConditions(target.When, graph.Host, graph.Target, graph.Conditions, node.Features) {
					pkg.Targets = append(pkg.Targets, metadataTargetFor(root, graph, node, entry.Name, target, profile))
				}
			}
			result.Packages = append(result.Packages, pkg)
		})
		if err != nil {
			return err
		}
		report.Graphs = append(report.Graphs, result)
	}
	return writeJSON(out, report)
}

func metadataTargetFor(root string, graph model.Graph, node *model.Node, name string, target model.Target, profile model.Profile) metadataTarget {
	t := metadataTarget{Name: target.Name, Kind: target.Kind, CXXStandard: target.CXXStandard, Export: target.Export,
		PublicIncludes: append([]string{}, target.PublicHeaders...), PrivateIncludes: append([]string{}, target.IncludeDirs...),
		PublicDefines: append([]string{}, target.PublicDefines...), PrivateDefines: append([]string{}, target.Defines...)}
	if t.Kind == "lib" {
		t.Kind = profile.Linkage + "lib"
	}
	conditions := maps.Clone(graph.Conditions)
	if conditions == nil {
		conditions = make(map[string]string)
	}
	if conditions["linkage"] == "" && model.LibraryTarget(t.Kind) {
		conditions["linkage"] = strings.TrimSuffix(t.Kind, "lib")
	}
	for _, row := range target.Platform {
		if model.MatchesFeatureConditions(row.When, graph.Host, graph.Target, conditions, node.Features) {
			t.PrivateIncludes = append(t.PrivateIncludes, row.IncludeDirs...)
			t.PublicDefines = append(t.PublicDefines, row.PublicDefines...)
			t.PrivateDefines = append(t.PrivateDefines, row.Defines...)
		}
	}
	if node.Prebuilt != nil {
		if component, ok := node.Prebuilt.Components[name+"/"+target.Name]; ok {
			file := func(name string) string {
				if name == "" {
					return ""
				}
				return filepath.Join(node.Prebuilt.Root, filepath.FromSlash(name))
			}
			t.Kind, t.Library, t.ImportLibrary = component.Kind, file(component.Library), file(component.ImportLibrary)
			t.PublicIncludes = t.PublicIncludes[:0]
			for _, dir := range component.Includes {
				t.PublicIncludes = append(t.PublicIncludes, file(dir))
			}
			t.PublicDefines = append(t.PublicDefines[:0], component.Defines...)
			for _, runtime := range component.RuntimeFiles {
				t.RuntimeFiles = append(t.RuntimeFiles, file(runtime))
			}
			if t.Export == nil {
				t.Export = component.Export
			}
		}
	}
	if node.Prebuilt == nil && !strings.HasPrefix(node.ID, "host:") {
		t.Output, t.ImportLibrary = build.ActiveArtifactPaths(root, graph, node.ID, t.Name, t.Kind, profile.Name)
		if model.LibraryTarget(t.Kind) {
			t.Library = t.Output
		}
	}
	return t
}
