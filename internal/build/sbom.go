package build

import (
	"cmp"
	"runtime/debug"
	"slices"

	"cpx/internal/model"
	"cpx/internal/sbom"
	"cpx/internal/wasigen"
)

// Use the units selected for the build, which can be a subset of the lock's
// dependency graph. Only the library units contribute to an exported SDK.
func inventoryForBuild(opt Options, graphs []model.Graph, plans []*plan) *sbom.Inventory {
	inventory := &sbom.Inventory{
		Target: opt.Target, Profile: opt.Profile, Toolchain: opt.Tools.ID, ToolchainFlavor: opt.Tools.Flavor,
	}
	components := make(map[string]*sbom.Component)
	roots := make(map[string]bool)
	for i, p := range plans {
		for _, u := range p.units {
			if opt.Export && !library(u.kind) {
				continue
			}
			if inventory.WASIRuntime == nil && slices.ContainsFunc(u.generators, func(g model.Generator) bool { return g.Kind == "wasi" }) {
				inventory.WASIRuntime = wasiRuntimeInventory()
			}
			component := components[u.nodeID]
			if component == nil {
				component = sourceComponent(u, graphs[i].Nodes[u.nodeID])
				components[u.nodeID] = component
			}
			for _, dep := range u.dependencies {
				if dep.unit.nodeID != u.nodeID {
					component.Dependencies = append(component.Dependencies, dep.unit.nodeID)
				}
			}
			if (opt.Export || u == p.root) && !roots[u.nodeID] {
				roots[u.nodeID] = true
				inventory.Roots = append(inventory.Roots, u.nodeID)
			}
		}
	}
	for _, component := range components {
		inventory.Components = append(inventory.Components, *component)
	}
	return inventory
}

func wasiRuntimeInventory() *sbom.GeneratorRuntime {
	runtime := &sbom.GeneratorRuntime{Module: "github.com/tetratelabs/wazero", Version: wasigen.RuntimeVersion}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == runtime.Module && dep.Replace == nil && dep.Version == runtime.Version {
				runtime.ModuleSum = dep.Sum
				break
			}
		}
	}
	return runtime
}

func sourceComponent(u *unit, node *model.Node) *sbom.Component {
	component := &sbom.Component{
		Key: u.nodeID, Name: u.pkg, Version: u.packageVersion, ABI: u.packageABI, Revision: u.packageRevision,
	}
	if node.SourceTreeImmutable && node.SourceTreeSHA256 != "" {
		component.ArchiveSHA256 = node.Manifest.Source.SHA256
		component.TreeSHA256 = node.SourceTreeSHA256
		for _, file := range node.Manifest.Source.Files {
			component.RawFiles = append(component.RawFiles, sbom.File{Path: file.Path, SHA256: file.SHA256})
		}
		slices.SortFunc(component.RawFiles, func(a, b sbom.File) int { return cmp.Compare(a.Path, b.Path) })
		if patches := node.SourcePatches; patches != nil {
			component.OriginalSHA256 = patches.OriginalTreeSHA256
			component.OverlaySHA256 = patches.OverlaySHA256
			component.Patches = slices.Clone(patches.SHA256)
		}
	}
	return component
}
