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

	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/sbom"
	"kaede/internal/sdkglue"
)

// exportViewFiles 隔离构建视图中专供安装使用的文件，真正安装时会去掉这一层目录。
const exportViewFiles = ".export"

// exportSnapshot 保存导出前捕获的源码、头文件和许可信息，
// 以及构建后绑定的安装文件、组件接口和运行库选择。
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

// exportHeaderTree 关联一个公开包含目录与安装位置。文件数用于构建后发现目录中条目的增减。
type exportHeaderTree struct {
	packageDir, directory, destination string
	files                              int
}

// installCopy 把已经验证的视图文件映射到 SDK 内的最终相对位置。
type installCopy struct {
	destination string
	file        productFile
}

// exportManifest 描述整份安装的格式、目标、工具链与组件列表，序列化后的摘要写入构建记录。
type exportManifest struct {
	Format         int                 `json:"format"`
	Target         string              `json:"target"`
	Profile        string              `json:"profile"`
	Toolchain      string              `json:"toolchain"`
	CompilerTarget string              `json:"compiler_target,omitempty"`
	Components     []exportedComponent `json:"components"`
}

// exportedComponent 将单个库的消费接口与来源版本、编译选项、ABI、模块、运行库及许可文件关联起来。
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

// exportedInterface 保存消费方需要的头文件、宏和链接依赖。
// 字段名称及序列化顺序须与格式 1 清单保持一致。
type exportedInterface struct {
	Name, Kind, Library, ImportLibrary    string
	IncludeDirs, Defines, SystemLibraries []string
	Public, Private                       []exportedDependency
	CXX                                   bool
	CXXStandard                           int
	CABI                                  bool `json:",omitempty"`
}

// exportedDependency 通过包名和目标名定位依赖，另存静态库是否需要整库链接。
type exportedDependency struct {
	Package, Target string
	WholeArchive    bool `json:",omitempty"`
}

// exportedOptions 记录生成二进制时生效的编译和链接策略，
// 指针字段保留未指定和显式关闭之间的区别。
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

// prepareExport 在编译前确定可导出的库，捕获公开头和许可证快照，
// 拒绝同一包名对应不同来源或版本。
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
			// 多个根目标可能共享同一库。这里只收集一次源文件，构建后还会核对各计划下的组件配置。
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

// exportIncludeDir 按包名、目标和头文件来源分配安装子目录，保持不同包含根的查找顺序。
func exportIncludeDir(u *unit, name string) string {
	return path.Join("include", u.pkg, u.name, name)
}

// walk 解析目录实际位置并检查其仍在包根内，跳过构建与仓库元数据，只把普通文件交给回调。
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
			if file != resolved && (entry.Name() == ".kaede" || entry.Name() == ".git") {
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

// addInput 取得原始文件摘要，分别登记其在构建视图与最终安装目录中的位置。
func (s *exportSnapshot) addInput(source, destination string, mode os.FileMode) error {
	if !exportRelative(destination) {
		return fmt.Errorf("unsafe export path %q", destination)
	}
	sum, _, err := readProduct(source)
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		// Windows 下 Go 的权限位只反映只读属性，普通可写文件统一按 0666 记录。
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

// addInstallFile 按大小写不敏感的目标路径检查冲突。
// 只有原始拼写、内容和权限都一致时才允许重复登记。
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

// hasHeaders 通过快照中已有文件判断是否需要向消费方公布该包含目录，避免引用空目录。
func (s *exportSnapshot) hasHeaders(dir string) bool {
	for name := range s.inputs {
		if strings.HasPrefix(name, path.Join(exportViewFiles, dir)+"/") {
			return true
		}
	}
	return false
}

// finish 在原生构建结束后将库、导入库及运行时文件绑定到已核实的输出。
// 合并各计划的组件和运行库配置，生成安装清单、构建记录及可选的 CMake 接口。
func (s *exportSnapshot) finish(ctx context.Context, stage string, plans []*plan, outputs []stagedProduct) ([]stagedProduct, error) {
	if err := s.checkSources(ctx); err != nil {
		return nil, err
	}
	native := make(map[string]stagedProduct, len(outputs))
	for _, file := range outputs {
		native[file.path] = file
	}
	// 只能从本次视图收集到的产物建立安装映射，不能临时在工作区寻找同名文件替代。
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
			// 同一组件由多份计划导出时，完整的接口与构建配置都必须一致。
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
	// 先冻结安装清单，再用它的实际字节摘要生成构建记录，便于消费时发现两份文件不匹配。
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
		// 即使能够直接复用已发布的视图，也要排除公开文件在原生任务执行期间发生变化的情况。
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

// exportMetadata 以固定缩进和末尾换行编码安装元数据，使摘要与最终写出的文件字节一致。
func exportMetadata(destination string, value any) (stagedProduct, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return stagedProduct{}, err
	}
	return exportData(destination, append(data, '\n')), nil
}

// exportData 将内存数据包装成带内容摘要、安装权限和视图内路径的产物。
func exportData(destination string, data []byte) stagedProduct {
	sum := sha256.Sum256(data)
	return stagedProduct{productFile: productFile{path.Join(exportViewFiles, destination), hex.EncodeToString(sum[:]), exportMetadataMode()}, data: data}
}

// component 从构建单元提取可迁移的消费接口，登记公开头和可导出的模块，
// 并保留依赖的可见性与链接语义。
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
	// 公开宏直接传给 SDK 消费方，冲突赋值和含本机绝对路径的值都会破坏接口的可复用性。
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
	// 重新导出预编译组件时保留原先的 ABI 与实际编译选项，避免把消费方配置误记为生产方配置。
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

// exportLicense 按包名隔离许可文件，保留包内相对路径以区分来自不同子目录的同名文件。
func (u *unit) exportLicense(input string) string {
	rel, _ := filepath.Rel(u.dir, input)
	return path.Join("share/licenses/packages", u.pkg, filepath.ToSlash(rel))
}

// checkSources 再次枚举头文件和许可证集合，捕获新增、删除或替换路径，
// 文件内容稍后按摘要逐一检查。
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

// windowsRuntimeFiles 收集经工具链校验的 Windows 运行库。按需附带 ASan，
// 调试 CRT 只允许用于本地开发环境。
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

// exportMetadataMode 返回与当前平台实际读取结果一致的元数据文件权限。
func exportMetadataMode() os.FileMode {
	if runtime.GOOS == "windows" {
		return 0o666
	}
	return 0o644
}

// exportRelative 校验安装相对路径已规范化且可跨平台使用，
// 排除保留字符和以点或空格结尾的路径分量。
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

// exportWithin 用相对路径判定目录包含关系，Windows 上先折叠大小写，
// 避免把不同拼写当作不同目录。
func exportWithin(dir, name string) bool {
	if runtime.GOOS == "windows" {
		dir, name = strings.ToLower(dir), strings.ToLower(name)
	}
	rel, err := filepath.Rel(dir, name)
	return err == nil && filepath.IsLocal(rel)
}
