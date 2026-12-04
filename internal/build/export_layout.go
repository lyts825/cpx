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

	"cpx/internal/exportmeta"
	"cpx/internal/model"
	"cpx/internal/platform"
)

const exportViewFiles = ".export"

type exportSnapshot struct {
	opt          Options
	protected    []string
	headerTrees  []exportHeaderTree
	licenses     map[string][]string
	inputs       map[string]stagedProduct
	installFiles map[string]installCopy
	packages     []exportmeta.Package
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
	Format     int                 `json:"format"`
	Target     string              `json:"target"`
	Profile    string              `json:"profile"`
	Toolchain  string              `json:"toolchain"`
	Components []exportedComponent `json:"components"`
}

type exportedComponent struct {
	Package         string            `json:"package"`
	Version         string            `json:"version"`
	ABI             string            `json:"abi,omitempty"`
	Revision        int               `json:"revision,omitempty"`
	Features        []string          `json:"features,omitempty"`
	Runtime         string            `json:"cxx_runtime,omitempty"`
	RuntimeFiles    []string          `json:"runtime_files,omitempty"`
	Licenses        []string          `json:"licenses,omitempty"`
	CompilerOptions exportedOptions   `json:"compiler_options"`
	Interface       exportmeta.Target `json:"interface"`
}

type exportedOptions struct {
	CStandard    string `json:"c_standard,omitempty"`
	CXXStandard  string `json:"cxx_standard,omitempty"`
	DebugInfo    string `json:"debug_info,omitempty"`
	Optimization string `json:"optimization,omitempty"`
	CPU          string `json:"cpu,omitempty"`
	Exceptions   *bool  `json:"exceptions,omitempty"`
	RTTI         *bool  `json:"rtti,omitempty"`
}

func prepareExport(ctx context.Context, plans []*plan, opt Options) (*exportSnapshot, error) {
	s := &exportSnapshot{opt: opt, protected: []string{opt.Root}, inputs: make(map[string]stagedProduct), licenses: make(map[string][]string),
		installFiles: make(map[string]installCopy)}
	seenUnits := make(map[string]bool)
	packageRoots := make(map[string]string)
	for _, p := range plans {
		for _, u := range p.units {
			if !library(u.kind) || seenUnits[u.key] {
				continue
			}
			seenUnits[u.key] = true
			if previous, ok := packageRoots[strings.ToLower(u.pkg)]; ok && previous != u.dir {
				return nil, fmt.Errorf("export package name %q has multiple source roots", u.pkg)
			}
			packageRoots[strings.ToLower(u.pkg)] = u.dir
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
			if _, ok := s.licenses[u.dir]; !ok {
				files := licenses(u.dir)
				s.licenses[u.dir] = files
				for _, input := range files {
					if err := s.addInput(input, path.Join("share/licenses/packages", u.pkg, filepath.Base(input)), 0o644); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if len(seenUnits) == 0 {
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
	manifest := exportManifest{Format: 1, Target: s.opt.Target, Profile: s.opt.Profile, Toolchain: s.opt.Tools.ID}
	components := make(map[string]exportedComponent)
	usesBinary := false
	for _, p := range plans {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var cxxRuntime []string
		if p.runtimeFile != "" {
			destination := path.Join("lib", filepath.Base(p.runtimeFile))
			if err := bind(p.runtimeFile, destination); err != nil {
				return nil, err
			}
			cxxRuntime = append(cxxRuntime, destination)
		}
		if model.OSForTarget(s.opt.Target) == "windows" && p.runtime == "shared" {
			files, err := s.windowsRuntimeFiles()
			if err != nil {
				return nil, err
			}
			cxxRuntime = append(cxxRuntime, files...)
		}
		for _, u := range p.units {
			if !library(u.kind) {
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
			component, err := s.component(p, u, filepath.ToSlash(name), filepath.ToSlash(implib), cxxRuntime)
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
	var last *exportmeta.Package
	for _, id := range ids {
		component := components[id]
		manifest.Components = append(manifest.Components, component)
		if last == nil || last.Name != component.Package {
			s.packages = append(s.packages, exportmeta.Package{Name: component.Package, Version: component.Version, Target: s.opt.Target})
			last = &s.packages[len(s.packages)-1]
		}
		if last.Version != component.Version {
			return nil, fmt.Errorf("multiple installed versions of package %q", last.Name)
		}
		last.Targets = append(last.Targets, component.Interface)
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	destination := "share/cpx/install.json"
	sum := sha256.Sum256(data)
	description := stagedProduct{productFile: productFile{path.Join(exportViewFiles, destination), hex.EncodeToString(sum[:]), exportMetadataMode()}, data: data}
	if err := s.addInstallFile(destination, description); err != nil {
		return nil, err
	}
	outputs = append(outputs, description)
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

func (s *exportSnapshot) component(p *plan, u *unit, lib, implib string, runtimeFiles []string) (exportedComponent, error) {
	target := exportmeta.Target{Name: u.name, Kind: u.kind, Library: lib, ImportLibrary: implib, CXX: u.cxx,
		CXXStandard: model.CXXLevel(u.publicStandard), Defines: slices.Clone(u.publicDefines)}
	if header := u.publicGeneratedHeader(); header != "" {
		dir := exportIncludeDir(u, "generated")
		if err := s.addInput(header, path.Join(dir, filepath.Base(header)), 0o644); err != nil {
			return exportedComponent{}, err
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
		name, framework, valid := platform.ParseSystemLibrary(value)
		if !valid {
			return exportedComponent{}, fmt.Errorf("invalid system library %q", value)
		}
		if framework {
			target.Frameworks = append(target.Frameworks, name)
		} else {
			target.SystemLibraries = append(target.SystemLibraries, name)
		}
	}
	for _, dep := range u.dependencies {
		dependency := exportmeta.Dependency{Package: dep.unit.pkg, Target: dep.unit.name}
		if dep.public {
			target.Public = append(target.Public, dependency)
		} else {
			target.Private = append(target.Private, dependency)
		}
	}
	for _, define := range target.Defines {
		_, value, _ := strings.Cut(define, "=")
		value = strings.Trim(value, `"' `)
		if strings.HasPrefix(value, "/") || strings.HasPrefix(value, `\`) || len(value) >= 3 && value[1] == ':' && (value[2] == '/' || value[2] == '\\') {
			return exportedComponent{}, fmt.Errorf("public definition %q on %s/%s contains an absolute path", strings.SplitN(define, "=", 2)[0], u.pkg, u.name)
		}
	}
	var notices []string
	for _, input := range s.licenses[u.dir] {
		notices = append(notices, path.Join("share/licenses/packages", u.pkg, filepath.Base(input)))
	}
	options := exportedOptions{CStandard: u.cStandard, CXXStandard: u.standard, DebugInfo: u.debugInfo,
		Optimization: p.profile.Optimization, CPU: p.profile.CPU, Exceptions: p.profile.Exceptions, RTTI: p.profile.RTTI}
	runtimeMode := p.runtime
	if u.kind != "sharedlib" {
		runtimeMode, runtimeFiles = "", nil
	}
	if u.kind == "header-only" {
		options = exportedOptions{}
	}
	return exportedComponent{Package: u.pkg, Version: u.packageVersion, ABI: u.packageABI, Revision: u.packageRevision,
		Features: u.features, Runtime: runtimeMode, RuntimeFiles: runtimeFiles, Licenses: notices, CompilerOptions: options, Interface: target}, nil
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
	for dir, files := range s.licenses {
		if !slices.Equal(files, licenses(dir)) {
			return fmt.Errorf("export licenses in %q changed during the build", dir)
		}
	}
	return nil
}

func (s *exportSnapshot) windowsRuntimeFiles() ([]string, error) {
	var files []string
	for _, dir := range s.opt.Tools.RuntimeDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".dll") {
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
