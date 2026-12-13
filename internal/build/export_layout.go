package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"cpx/internal/envshim"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/sbom"
	"cpx/internal/sdkglue"
)

const exportViewFiles = ".export"

type exportSnapshot struct {
	opt              Options
	protected        []string
	headerTrees      []exportHeaderTree
	licenses         map[licenseSource][]string
	inputs           map[string]stagedProduct
	installFiles     map[string]installCopy
	inventory        *sbom.Inventory
	trace            exportTrace
	directComponents []string
	crt              string
	cxxRuntime       string
}

type exportHeaderTree struct {
	packageDir, directory, destination string
	files                              int
}

type installCopy struct {
	destination string
	file        productFile
}

type exportManifest struct {
	Format         int                 `json:"format"`
	Target         string              `json:"target"`
	Profile        string              `json:"profile"`
	Toolchain      string              `json:"toolchain"`
	CompilerTarget string              `json:"compiler_target,omitempty"`
	Components     []exportedComponent `json:"components"`
}

type exportedComponent struct {
	BinaryABI             *model.BinaryABI       `json:"binary_abi,omitempty"`
	Export                *model.TargetExport    `json:"export,omitempty"`
	Package               string                 `json:"package"`
	Version               string                 `json:"version"`
	ABI                   string                 `json:"abi,omitempty"`
	Revision              int                    `json:"revision,omitempty"`
	Features              []string               `json:"features,omitempty"`
	Runtime               string                 `json:"cxx_runtime,omitempty"`
	RuntimeFiles          []string               `json:"runtime_files,omitempty"`
	Licenses              []string               `json:"licenses,omitempty"`
	CompilerOptions       exportedOptions        `json:"compiler_options"`
	Interface             exportedInterface      `json:"interface"`
	DefaultExport         *bool                  `json:"default_export,omitempty"`
	ProfileSettingsSHA256 string                 `json:"profile_settings_sha256,omitempty"`
	Modules               []model.PrebuiltModule `json:"modules,omitempty"`
}

// Keep the format 1 manifest's field names and serialization order.
type exportedInterface struct {
	Name, Kind, Library, ImportLibrary    string
	IncludeDirs, Defines, SystemLibraries []string
	Public, Private                       []exportedDependency
	CXX                                   bool
	CXXStandard                           int
	CABI                                  bool `json:",omitempty"`
}

type exportedDependency struct {
	Package, Target string
	WholeArchive    bool `json:",omitempty"`
}

type exportedOptions struct {
	CStandard        string   `json:"c_standard,omitempty"`
	CXXStandard      string   `json:"cxx_standard,omitempty"`
	DebugInfo        string   `json:"debug_info,omitempty"`
	Optimization     string   `json:"optimization,omitempty"`
	CPU              string   `json:"cpu,omitempty"`
	Exceptions       *bool    `json:"exceptions,omitempty"`
	RTTI             *bool    `json:"rtti,omitempty"`
	Warnings         string   `json:"warnings,omitempty"`
	WarningsAsErrors *bool    `json:"warnings_as_errors,omitempty"`
	Visibility       string   `json:"visibility,omitempty"`
	Assertions       *bool    `json:"assertions,omitempty"`
	Sanitize         []string `json:"sanitize,omitempty"`
	LTO              string   `json:"lto,omitempty"`
	Strip            string   `json:"strip,omitempty"`
	GCSections       *bool    `json:"gc_sections,omitempty"`
}

func prepareExport(ctx context.Context, plans []*plan, opt Options) (*exportSnapshot, error) {
	s := &exportSnapshot{opt: opt, protected: []string{opt.Root}, inputs: make(map[string]stagedProduct), licenses: make(map[licenseSource][]string),
		installFiles: make(map[string]installCopy), trace: exportTrace{components: make(map[string]bool)}}
	seenUnits := make(map[string]bool)
	type packageSource struct{ name, version, directory string }
	packages := make(map[string]packageSource)
	for _, p := range plans {
		for _, u := range p.units {
			if !library(u.kind) || opt.ExportExcludeRoot && u == p.root {
				continue
			}
			key := strings.ToLower(u.pkg)
			source := packageSource{u.pkg, u.packageVersion, u.dir}
			if previous, ok := packages[key]; ok && previous != source {
				switch {
				case previous.directory != source.directory:
					return nil, fmt.Errorf("export package name %q has multiple source roots", source.name)
				case previous.name != source.name:
					return nil, fmt.Errorf("export packages %q and %q have the same name", previous.name, source.name)
				default:
					return nil, fmt.Errorf("multiple installed versions of package %q", source.name)
				}
			}
			packages[key] = source
			s.trace.components[u.pkg+"/"+u.name] = true
			if seenUnits[u.key] {
				continue
			}
			seenUnits[u.key] = true
			s.trace.addDependencyRoot(opt.Root, u)
			s.protected = append(s.protected, u.dir)
			for i, dir := range u.publicIncludes {
				tree := exportHeaderTree{packageDir: u.dir, directory: dir, destination: exportIncludeDir(u, strconv.Itoa(i))}
				if err := tree.walk(ctx, func(file, relative string) error {
					tree.files++
					return s.addInput(file, path.Join(tree.destination, relative), 0o644)
				}); err != nil {
					return nil, fmt.Errorf("export %s/%s public headers: %w", u.pkg, u.name, err)
				}
				s.headerTrees = append(s.headerTrees, tree)
			}
			if u.prebuilt != nil {
				for _, name := range u.prebuilt.component.Licenses {
					file, err := u.prebuilt.verifiedFile(name)
					if err != nil {
						return nil, err
					}
					if err := s.addInput(file, name, 0o644); err != nil {
						return nil, err
					}
				}
				continue
			}
			notices := u.licenseSource()
			if _, ok := s.licenses[notices]; !ok {
				files, err := notices.files()
				if err != nil {
					return nil, err
				}
				s.licenses[notices] = files
				for _, input := range files {
					if err := s.addInput(input, u.exportLicense(input), 0o644); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if len(seenUnits) == 0 && !opt.ExportAllowEmpty {
		return nil, fmt.Errorf("no libraries to export from the selected targets")
	}
	return s, nil
}

func exportIncludeDir(u *unit, name string) string {
	return path.Join("include", u.pkg, u.name, name)
}

func (tree exportHeaderTree) walk(ctx context.Context, visit func(file, relative string) error) error {
	root, err := platform.CanonicalPath(tree.packageDir)
	if err != nil {
		return fmt.Errorf("resolve package directory %q: %w", tree.packageDir, err)
	}
	resolved, err := platform.CanonicalPath(tree.directory)
	if err != nil {
		return fmt.Errorf("resolve include directory %q: %w", tree.directory, err)
	}
	if !exportWithin(root, resolved) {
		return fmt.Errorf("header directory %q points outside its package", tree.directory)
	}
	return filepath.WalkDir(resolved, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			if file != resolved && (entry.Name() == ".cpx" || entry.Name() == ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(resolved, file)
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("header tree contains a non-regular file %q", file)
		}
		return visit(file, filepath.ToSlash(rel))
	})
}

func (s *exportSnapshot) addInput(source, destination string, mode os.FileMode) error {
	if !exportRelative(destination) {
		return fmt.Errorf("unsafe export path %q", destination)
	}
	sum, _, err := readProduct(source)
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		// Go reports only the Windows read-only bit as part of Mode().Perm().
		mode = 0o666
	}
	file := stagedProduct{source: source, productFile: productFile{path.Join(exportViewFiles, destination), sum, mode}}
	if err := s.addInstallFile(destination, file); err != nil {
		return err
	}
	if _, ok := s.inputs[file.path]; ok {
		return nil
	}
	s.inputs[file.path] = file
	return nil
}

func (s *exportSnapshot) addInstallFile(destination string, file stagedProduct) error {
	if !exportRelative(destination) {
		return fmt.Errorf("unsafe export path %q", destination)
	}
	key := strings.ToLower(destination)
	if previous, ok := s.installFiles[key]; ok && (previous.file.digest != file.digest || previous.file.mode != file.mode || previous.destination != destination) {
		return fmt.Errorf("export path %q conflicts with %q", destination, previous.destination)
	}
	s.installFiles[key] = installCopy{destination: destination, file: file.productFile}
	return nil
}

func (s *exportSnapshot) hasHeaders(dir string) bool {
	for name := range s.inputs {
		if strings.HasPrefix(name, path.Join(exportViewFiles, dir)+"/") {
			return true
		}
	}
	return false
}

func (s *exportSnapshot) finish(ctx context.Context, stage string, plans []*plan, outputs []stagedProduct) ([]stagedProduct, error) {
	if err := s.checkSources(ctx); err != nil {
		return nil, err
	}
	native := make(map[string]stagedProduct, len(outputs))
	for _, file := range outputs {
		native[file.path] = file
	}
	bind := func(source, destination string) error {
		relative, err := filepath.Rel(stage, source)
		file, found := native[filepath.ToSlash(relative)]
		if err != nil || !found {
			return fmt.Errorf("export product %q is missing from the verified build view", source)
		}
		return s.addInstallFile(destination, file)
	}
	manifest := exportManifest{Format: 1, Target: s.opt.Target, Profile: s.opt.Profile, Toolchain: s.opt.Tools.ID,
		CompilerTarget: s.opt.Tools.CompilerTarget}
	if s.opt.ExportAllowEmpty {
		manifest.Components = []exportedComponent{}
	}
	components := make(map[string]exportedComponent)
	direct := make(map[string]bool)
	s.cxxRuntime = "c-only"
	usesBinary := false
	for _, p := range plans {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, dep := range p.root.dependencies {
			if library(dep.unit.kind) {
				direct[dep.unit.pkg+"/"+dep.unit.name] = true
			}
		}
		if !s.opt.ExportExcludeRoot && library(p.root.kind) {
			direct[p.root.pkg+"/"+p.root.name] = true
		}
		if p.profile.CRT != "" {
			if s.crt != "" && s.crt != p.profile.CRT {
				return nil, fmt.Errorf("RUNTIME_ABI_CONFLICT: mixed CRT settings %s and %s in one prefix", s.crt, p.profile.CRT)
			}
			s.crt = p.profile.CRT
		}
		if p.runtime == "shared" || p.runtime == "static" && s.cxxRuntime == "c-only" {
			s.cxxRuntime = p.runtime
		}
		var cxxRuntime []string
		if p.runtimeFile != "" {
			destination := path.Join("lib", filepath.Base(p.runtimeFile))
			if err := bind(p.runtimeFile, destination); err != nil {
				return nil, err
			}
			cxxRuntime = append(cxxRuntime, destination)
		}
		usesASan := slices.Contains(p.profile.Sanitize, "address")
		if model.OSForTarget(s.opt.Target) == "windows" && (p.runtime == "shared" || usesASan) {
			files, err := s.windowsRuntimeFiles(usesASan)
			if err != nil {
				return nil, err
			}
			cxxRuntime = append(cxxRuntime, files...)
		}
		for _, u := range p.units {
			if !library(u.kind) || s.opt.ExportExcludeRoot && u == p.root {
				continue
			}
			name, implib := outputNames(s.opt.Target, u)
			if name != "" {
				usesBinary = true
				if err := bind(u.output, filepath.ToSlash(name)); err != nil {
					return nil, err
				}
			}
			if implib != "" {
				if err := bind(u.importLibrary, filepath.ToSlash(implib)); err != nil {
					return nil, err
				}
			}
			runtimeFiles := slices.Clone(cxxRuntime)
			if u.prebuilt != nil {
				runtimeFiles = slices.Clone(u.prebuilt.component.RuntimeFiles)
				for i, file := range u.runtimeFiles {
					if err := bind(file, runtimeFiles[i]); err != nil {
						return nil, err
					}
				}
			}
			component, err := s.component(p, u, filepath.ToSlash(name), filepath.ToSlash(implib), runtimeFiles)
			if err != nil {
				return nil, err
			}
			id := u.pkg + "/" + u.name
			if previous, ok := components[id]; ok && !reflect.DeepEqual(previous, component) {
				return nil, fmt.Errorf("incompatible configurations for exported target %s", id)
			}
			components[id] = component
		}
	}
	if usesBinary {
		for _, input := range s.opt.Tools.LicenseFiles {
			rel, err := filepath.Rel(s.opt.Tools.Root, input)
			if err != nil || !filepath.IsLocal(rel) {
				return nil, fmt.Errorf("toolchain license is outside its root: %q", input)
			}
			if err := s.addInput(input, path.Join("share/licenses/toolchain", filepath.ToSlash(rel)), 0o644); err != nil {
				return nil, err
			}
		}
	}
	ids := make([]string, 0, len(components))
	for id := range components {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		manifest.Components = append(manifest.Components, components[id])
		if direct[id] {
			s.directComponents = append(s.directComponents, id)
		}
	}
	description, err := exportMetadata("share/cpx/install.json", manifest)
	if err != nil {
		return nil, err
	}
	receipt, err := exportMetadata(exportReceiptPath, s.trace.receipt(s.opt, description.digest))
	if err != nil {
		return nil, err
	}
	metadata := []stagedProduct{description, receipt}
	if s.opt.CMakeBridge {
		metadata = append(metadata, exportData("lib/cmake/cpx/cpxConfig.cmake", cmakeConfig))
		var installation envshim.Installation
		if err := json.Unmarshal(description.data, &installation); err != nil {
			return nil, err
		}
		if err := sdkglue.Generate(installation.Components, func(name, content string) error {
			metadata = append(metadata, exportData("lib/"+name, []byte(content)))
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for _, file := range metadata {
		destination := strings.TrimPrefix(file.path, exportViewFiles+"/")
		if err := s.addInstallFile(destination, file); err != nil {
			return nil, err
		}
		outputs = append(outputs, file)
	}
	for _, input := range s.inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A public file changed while the native DAG was running. In particular,
		// a warm view hit must not skip this check against the source snapshot.
		sum, _, err := readProduct(input.source)
		if err != nil {
			return nil, err
		}
		if sum != input.digest {
			return nil, fmt.Errorf("export input %q changed during the build", input.source)
		}
		outputs = append(outputs, input)
	}
	return outputs, nil
}

func exportMetadata(destination string, value any) (stagedProduct, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return stagedProduct{}, err
	}
	return exportData(destination, append(data, '\n')), nil
}

func exportData(destination string, data []byte) stagedProduct {
	sum := sha256.Sum256(data)
	return stagedProduct{productFile: productFile{path.Join(exportViewFiles, destination), hex.EncodeToString(sum[:]), exportMetadataMode()}, data: data}
}

func (s *exportSnapshot) component(p *plan, u *unit, lib, implib string, runtimeFiles []string) (exportedComponent, error) {
	target := exportedInterface{Name: u.name, Kind: u.kind, Library: lib, ImportLibrary: implib, CXX: u.cxx, CABI: u.cABIBoundary(),
		CXXStandard: model.CXXLevel(u.publicStandard), Defines: slices.Clone(u.publicDefines)}
	if generated := u.publicGeneratedDir(); generated != "" {
		dir := exportIncludeDir(u, "generated")
		for _, header := range u.publicGeneratedHeaders() {
			relative, err := filepath.Rel(generated, header)
			if err != nil || !filepath.IsLocal(relative) {
				return exportedComponent{}, fmt.Errorf("invalid public generated header %q", header)
			}
			if err := s.addInput(header, path.Join(dir, filepath.ToSlash(relative)), 0o644); err != nil {
				return exportedComponent{}, err
			}
		}
		target.IncludeDirs = append(target.IncludeDirs, dir)
	}
	if u.mappedHeaders.Path != "" {
		dir := exportIncludeDir(u, "mapped")
		for alias := range u.headerMap {
			header := filepath.Join(u.mappedHeaders.Path, filepath.FromSlash(alias))
			if err := s.addInput(header, path.Join(dir, alias), 0o644); err != nil {
				return exportedComponent{}, err
			}
		}
		target.IncludeDirs = append(target.IncludeDirs, dir)
	}
	for _, group := range u.generatedGroups {
		if !group.public || len(group.headers) == 0 {
			continue
		}
		dir := exportIncludeDir(u, "generate-"+group.name)
		for _, header := range group.headers {
			source := filepath.Join(group.root.Path, filepath.FromSlash(header))
			if err := s.addInput(source, path.Join(dir, header), 0o644); err != nil {
				return exportedComponent{}, err
			}
		}
		target.IncludeDirs = append(target.IncludeDirs, dir)
	}
	for i := range u.publicIncludes {
		dir := exportIncludeDir(u, strconv.Itoa(i))
		if s.hasHeaders(dir) {
			target.IncludeDirs = append(target.IncludeDirs, dir)
		}
	}
	for _, value := range unique(u.systemLibraries) {
		name, valid := platform.ParseSystemLibrary(value)
		if !valid {
			return exportedComponent{}, fmt.Errorf("invalid system library %q", value)
		}
		target.SystemLibraries = append(target.SystemLibraries, name)
	}
	for _, dep := range u.dependencies {
		dependency := exportedDependency{Package: dep.unit.pkg, Target: dep.unit.name, WholeArchive: dep.wholeArchive}
		if dep.public {
			target.Public = append(target.Public, dependency)
		} else {
			target.Private = append(target.Private, dependency)
		}
	}
	definitions := make(map[string]string)
	for _, define := range target.Defines {
		name, value, _ := strings.Cut(define, "=")
		if previous, ok := definitions[name]; ok && previous != define {
			return exportedComponent{}, fmt.Errorf("public definitions %q and %q on %s/%s assign the same macro", previous, define, u.pkg, u.name)
		}
		definitions[name] = define
		value = strings.Trim(value, `"' `)
		if strings.HasPrefix(value, "/") || strings.HasPrefix(value, `\`) || exportReceiptValue(define) != define {
			return exportedComponent{}, fmt.Errorf("public definition %q on %s/%s contains an absolute path", name, u.pkg, u.name)
		}
	}
	var notices []string
	for _, input := range s.licenses[u.licenseSource()] {
		notices = append(notices, u.exportLicense(input))
	}
	options := exportedOptions{CStandard: u.cStandard, CXXStandard: u.standard, DebugInfo: u.debugInfo,
		Optimization: u.optimization, CPU: p.profile.CPU, Exceptions: u.exceptions, RTTI: u.rtti,
		Warnings: u.warnings, WarningsAsErrors: u.warningsAsErrors, Visibility: u.visibility, Assertions: p.profile.Assertions,
		Sanitize: p.profile.Sanitize, LTO: p.profile.LTO, Strip: p.profile.Strip, GCSections: p.profile.GCSections}
	runtimeMode := p.runtime
	profileSettingsSHA256 := prebuiltProfileDigest(p.profile)
	if u.cABIBoundary() {
		runtimeMode, runtimeFiles = "c-only", nil
	}
	if u.kind != "sharedlib" {
		runtimeFiles = nil
		if !u.cxx || u.kind == "header-only" {
			runtimeMode = ""
		}
	}
	if u.kind == "header-only" {
		options = exportedOptions{}
	}
	abi := componentABI(u, p, s.opt.Tools)
	if u.prebuilt != nil {
		prior := u.prebuilt.component
		runtimeMode, notices = prior.Runtime, slices.Clone(prior.Licenses)
		profileSettingsSHA256 = prior.ProfileSettingsSHA256
		abi = prior.BinaryABI
		if u.kind != "header-only" {
			options.CStandard, options.CXXStandard = prior.Options.CStandard, prior.Options.CXXStandard
			options.CPU, options.LTO = prior.Options.CPU, prior.Options.LTO
			options.Exceptions, options.RTTI, options.Assertions = prior.Options.Exceptions, prior.Options.RTTI, prior.Options.Assertions
			options.Sanitize = slices.Clone(prior.Options.Sanitize)
		}
	}
	modules, err := s.exportModules(p, u)
	if err != nil {
		return exportedComponent{}, err
	}
	return exportedComponent{BinaryABI: abi, Export: u.export, Package: u.pkg, Version: u.packageVersion, ABI: u.packageABI, Revision: u.packageRevision,
		Features: exportReceiptValues(slices.Clone(u.features)), Runtime: runtimeMode, RuntimeFiles: runtimeFiles, Licenses: notices, CompilerOptions: options,
		Interface: target, DefaultExport: u.defaultExport, ProfileSettingsSHA256: profileSettingsSHA256, Modules: modules}, nil
}

func (u *unit) exportLicense(input string) string {
	rel, _ := filepath.Rel(u.dir, input)
	return path.Join("share/licenses/packages", u.pkg, filepath.ToSlash(rel))
}

func (s *exportSnapshot) checkSources(ctx context.Context) error {
	for _, tree := range s.headerTrees {
		count := 0
		if err := tree.walk(ctx, func(file, relative string) error {
			count++
			if s.inputs[path.Join(exportViewFiles, tree.destination, relative)].source != file {
				return fmt.Errorf("export header %q changed during the build", file)
			}
			return nil
		}); err != nil {
			return err
		}
		if tree.files != count {
			return fmt.Errorf("export header directory %q changed during the build", tree.directory)
		}
	}
	for src, files := range s.licenses {
		current, err := src.files()
		if err != nil {
			return err
		}
		if !slices.Equal(files, current) {
			return fmt.Errorf("export licenses in %q changed during the build", src.dir)
		}
	}
	return nil
}

func (s *exportSnapshot) windowsRuntimeFiles(usesASan bool) ([]string, error) {
	var files []string
	dirs := s.opt.Tools.RuntimeDirs
	if s.opt.Target == model.MSVCTarget && s.crt == "MDd" {
		if !s.opt.CMakeBridge {
			return nil, fmt.Errorf("TARGET_UNSUPPORTED: MDd is limited to local development environments")
		}
		dirs = s.opt.Tools.DebugRuntimeDirs
		if len(dirs) == 0 {
			return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: MSVC debug runtime is unavailable")
		}
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".dll") {
				continue
			}
			if !usesASan && strings.EqualFold(entry.Name(), windowsASanDLL) {
				continue
			}
			rel, err := filepath.Rel(s.opt.Tools.Root, filepath.Join(dir, entry.Name()))
			if err != nil {
				return nil, err
			}
			filename, verified := s.opt.Tools.VerifiedFile(filepath.ToSlash(rel))
			if !verified {
				continue
			}
			destination := path.Join("bin", entry.Name())
			if err := s.addInput(filename, destination, 0o755); err != nil {
				return nil, err
			}
			files = append(files, destination)
		}
	}
	return unique(files), nil
}

func exportMetadataMode() os.FileMode {
	if runtime.GOOS == "windows" {
		return 0o666
	}
	return 0o644
}

func exportRelative(name string) bool {
	if name == "." || path.Clean(name) != name || !packageRelative(name) || !filepath.IsLocal(name) || strings.ContainsAny(name, "<>\"|?*\r\n") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasSuffix(part, " ") || strings.HasSuffix(part, ".") {
			return false
		}
	}
	return true
}

func exportWithin(dir, name string) bool {
	if runtime.GOOS == "windows" {
		dir, name = strings.ToLower(dir), strings.ToLower(name)
	}
	rel, err := filepath.Rel(dir, name)
	return err == nil && filepath.IsLocal(rel)
}
