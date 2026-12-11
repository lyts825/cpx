package build

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/toolchain"
)

type prebuiltUnit struct {
	sdk       *model.PrebuiltPackage
	component model.PrebuiltComponent
	contract  *model.CABIContract
}

func (u *unit) sdkModule(source string) (model.PrebuiltModule, bool) {
	if u.prebuilt != nil {
		for _, module := range u.prebuilt.component.Modules {
			if u.prebuilt.file(module.Source) == source {
				return module, true
			}
		}
	}
	return model.PrebuiltModule{}, false
}

func (u *unit) cABIBoundary() bool {
	return u.cABI != nil || u.prebuilt != nil && u.prebuilt.component.CABI
}

func (b *prebuiltUnit) file(name string) string {
	if name == "" {
		return ""
	}
	return filepath.Join(b.sdk.Root, filepath.FromSlash(name))
}

func (b *prebuiltUnit) logicalPath(filename string) string {
	name, _ := filepath.Rel(b.sdk.Root, filename)
	return path.Join(actioncache.DependencyPath, "sdk", b.sdk.SHA256, filepath.ToSlash(name))
}

func (b *prebuiltUnit) verifyIncludes(ctx context.Context) error {
	if b.sdk.Immutable || len(b.component.Includes) == 0 {
		return nil
	}
	root, err := os.OpenRoot(b.sdk.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, dir := range b.component.Includes {
		seen := make(map[string]bool)
		if !exportRelative(dir) {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: unsafe SDK include directory %q", dir)
		}
		err := fs.WalkDir(root.FS(), dir, func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			if _, err := b.verifiedFile(name); err != nil {
				return err
			}
			seen[name] = true
			return nil
		})
		if err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK include directory %q: %w", dir, err)
		}
		for name := range b.sdk.Files {
			if strings.HasPrefix(name, dir+"/") && !seen[name] {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: missing SDK include asset %q", name)
			}
		}
	}
	return nil
}

func prebuiltIncompatible(name, field string, expected, actual any) error {
	return &model.PrebuiltMismatch{Component: name, Field: field, Expected: expected, Actual: actual}
}

func prebuiltProfileDigest(profile model.Profile) string {
	data, _ := json.Marshal(profile)
	return digest(string(data))
}

func (u *unit) bindPrebuilt(sdk *model.PrebuiltPackage, selected *model.Target, features []string) error {
	key := u.pkg + "/" + u.name
	component, ok := sdk.Components[key]
	if !ok || sdk.Package != "" && sdk.Package != u.pkg {
		return fmt.Errorf("PREBUILT_INCOMPATIBLE: SDK %s has no component %s for this package", sdk.SHA256, key)
	}
	if component.Kind != u.kind {
		return prebuiltIncompatible(key, "linkage", u.kind, component.Kind)
	}
	if component.Package != u.pkg || component.Name != u.name ||
		component.Version != u.packageVersion || component.ABI != u.packageABI ||
		(component.Revision != u.packageRevision && (sdk.Artifact == nil || component.Revision != 0)) {
		return fmt.Errorf("PREBUILT_INCOMPATIBLE: SDK component %s differs from its resolved package identity or kind", key)
	}
	if !selected.MatchesPrebuiltFiles(component) {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK component %s differs from the recipe's declared prebuilt assets", key)
	}
	if component.CABI && component.ABI != "c" {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK component %s declares a C ABI boundary without ABI c", key)
	}
	if selected.CABI != nil && !component.CABI {
		return fmt.Errorf("RUNTIME_ABI_CONFLICT: SDK component %s lacks its recipe's declared C ABI boundary", key)
	}
	wantFeatures := slices.Clone(features)
	haveFeatures := make([]string, 0, len(component.Features))
	for _, feature := range component.Features {
		if index := strings.LastIndexByte(feature, ':'); index >= 0 {
			feature = feature[index+1:]
		}
		haveFeatures = append(haveFeatures, feature)
	}
	slices.Sort(wantFeatures)
	slices.Sort(haveFeatures)
	if !slices.Equal(wantFeatures, haveFeatures) {
		return prebuiltIncompatible(key, "features", wantFeatures, haveFeatures)
	}
	if err := u.checkPrebuiltDependencies(component); err != nil {
		return err
	}
	u.dir = sdk.Root
	u.sourceTreeSHA256 = ""
	u.prebuilt = &prebuiltUnit{sdk: sdk, component: component, contract: selected.CABI}
	u.export = cmp.Or(selected.Export, component.Export)
	u.configure, u.assets = nil, nil
	u.cxx = component.CXX
	u.standard = selected.CXXStandard
	u.defaultExport = component.DefaultExport
	u.publicStandard = prebuiltPublicStandard(component.CXXStandard)
	if component.CXXStandard != 0 && u.publicStandard == "" {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: invalid C++ standard in %s", key)
	}
	u.publicDefines = slices.Clone(component.Defines)
	u.publicIncludes = make([]string, 0, len(component.Includes))
	for _, dir := range component.Includes {
		u.publicIncludes = append(u.publicIncludes, u.prebuilt.file(dir))
	}
	for _, module := range component.Modules {
		source, err := u.prebuilt.verifiedFile(module.Source)
		if err != nil || u.prebuilt.sdk.Files[module.Source].SHA256 != module.SHA256 {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: unverified SDK module source %q", module.Source)
		}
		u.sources = append(u.sources, source)
	}
	if len(component.Modules) != 0 {
		u.standard = component.Options.CXXStandard
		if u.standard == "" {
			u.standard = "c++20"
		}
	}
	u.systemLibraries = slices.Clone(component.SystemLibraries)
	for _, framework := range component.Frameworks {
		u.systemLibraries = append(u.systemLibraries, "framework:"+framework)
	}
	return nil
}

func (u *unit) checkPrebuiltDependencies(component model.PrebuiltComponent) error {
	var public, private []model.PrebuiltDependency
	for _, edge := range u.dependencies {
		dep := model.PrebuiltDependency{Package: edge.unit.pkg, Target: edge.unit.name, WholeArchive: edge.wholeArchive}
		if edge.public {
			public = append(public, dep)
		} else {
			private = append(private, dep)
		}
	}
	if !slices.Equal(public, component.Public) || !slices.Equal(private, component.Private) {
		return fmt.Errorf("PREBUILT_INCOMPATIBLE: %s link dependencies differ from the resolved component graph", u.key)
	}
	return nil
}

func (b *planner) localPrebuiltDependencies(sdk *model.PrebuiltPackage, pkg, name string) ([]dependency, error) {
	component := sdk.Components[pkg+"/"+name]
	var result []dependency
	for _, group := range []struct {
		deps   []model.PrebuiltDependency
		public bool
	}{{component.Public, true}, {component.Private, false}} {
		for _, edge := range group.deps {
			dependencyID := edge.Package + "/" + edge.Target
			dep, ok := sdk.Components[dependencyID]
			if !ok {
				return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: SDK component %s/%s requires missing %s", pkg, name, dependencyID)
			}
			selected := model.Target{Name: dep.Name, Kind: dep.Kind}
			projection := *sdk
			projection.Package = dep.Package
			node := &model.Node{Dir: projection.Root, Prebuilt: &projection, Manifest: &model.Manifest{
				Port: model.Port{Name: dep.Package, Version: dep.Version, ABI: dep.ABI, Revision: dep.Revision},
			}}
			for _, feature := range dep.Features {
				if index := strings.LastIndexByte(feature, ':'); index >= 0 {
					feature = feature[index+1:]
				}
				node.Features = append(node.Features, feature)
			}
			u, err := b.visitNode("sdk/"+projection.SHA256+"/"+dep.Package, node, &selected)
			if err != nil {
				return nil, err
			}
			if edge.WholeArchive && u.kind != "staticlib" {
				return nil, fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: whole-archive requires a static library, but %s has kind %s", u.key, u.kind)
			}
			result = append(result, dependency{unit: u, public: group.public, wholeArchive: edge.WholeArchive})
		}
	}
	return result, nil
}

func prebuiltPublicStandard(level int) string {
	for _, standard := range []string{"c++98", "c++03", "c++11", "c++14", "c++17", "c++20", "c++23", "c++26"} {
		if model.CXXLevel(standard) == level {
			return standard
		}
	}
	return ""
}

func placePrebuiltUnit(p *plan, u *unit, domain, main, importLib, target string, destinations map[string]string) ([]pendingProduct, string, string, error) {
	b := u.prebuilt
	u.output, u.importLibrary = b.file(b.component.Library), b.file(b.component.ImportLibrary)
	if main == "" {
		return nil, "", "", nil
	}
	if u.kind == "staticlib" && u != p.root {
		main = filepath.Join("archive", storageStem(u), filepath.Base(main))
	}
	output, implib := filepath.Join(domain, main), ""
	if importLib != "" {
		implib = filepath.Join(domain, importLib)
	}
	var files []pendingProduct
	add := func(name, dest string) error {
		expected := b.sdk.Files[name]
		key := "prebuilt:" + expected.SHA256
		if existing := destinations[dest]; existing != "" {
			if existing == key {
				return nil
			}
			if p.runtimeLibrary != "" && existing == "runtime:"+p.runtimeLibrary {
				actual, _, err := readProduct(p.runtimeLibrary)
				if err == nil && actual == expected.SHA256 {
					return nil
				}
			}
			return fmt.Errorf("RUNTIME_NAME_CONFLICT: %s conflicts at %s", u.key, filepath.Base(dest))
		}
		destinations[dest] = key
		files = append(files, pendingProduct{source: b.file(name), destination: dest, mode: expected.Mode, expectedSHA256: expected.SHA256})
		return nil
	}
	if err := add(b.component.Library, output); err != nil {
		return nil, "", "", err
	}
	if implib != "" {
		if err := add(b.component.ImportLibrary, implib); err != nil {
			return nil, "", "", err
		}
	}
	for _, name := range b.component.RuntimeFiles {
		dir := "lib"
		if model.OSForTarget(target) == "windows" {
			dir = "bin"
		}
		dest := filepath.Join(domain, dir, path.Base(name))
		if err := add(name, dest); err != nil {
			return nil, "", "", err
		}
		u.runtimeFiles = append(u.runtimeFiles, dest)
	}
	return files, output, implib, nil
}

func checkPrebuiltPlatform(sdk *model.PrebuiltPackage, tools *toolchain.Tools, profile model.Profile, hasABI bool) error {
	if sdk == nil || tools == nil || !filepath.IsAbs(sdk.Root) || !exportDigestName(sdk.SHA256) {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: incomplete verified SDK input")
	}
	for _, field := range []struct {
		name, expected, actual string
	}{
		{"target", tools.Target, sdk.Target},
		{"toolchain", tools.ID, sdk.Toolchain},
		{"compiler target", tools.CompilerTarget, cmp.Or(sdk.CompilerTarget, tools.CompilerTarget)},
	} {
		if field.expected != field.actual {
			return prebuiltIncompatible(sdk.Package, field.name, field.expected, field.actual)
		}
	}
	if !hasABI && profile.Name != sdk.Profile {
		return prebuiltIncompatible(sdk.Package, "profile", profile.Name, sdk.Profile)
	}
	return nil
}
