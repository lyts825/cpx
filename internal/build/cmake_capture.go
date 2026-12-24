package build

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/sdk"
	"kaede/internal/sdkglue"
	"kaede/internal/toolchain"
)

// CMakeCapture 汇总包作者侧探测到的已安装 CMake 目标、消费接口、依赖环境和构建参数，
// 供转换为 SDK。
type CMakeCapture struct {
	Project, Prefix, Environment, Cache, Output string
	Package                                     model.Package
	Target                                      model.Target
	Kind, Library, ImportLibrary                string
	Includes, Defines, LinkLibraries            []string
	Profile                                     model.Profile
	Toolchain                                   *toolchain.Tools
	CMakeID                                     string
	ConfigureArguments                          []string
}

// ExportCapturedCMake 检查输出位置与项目、安装前缀及依赖环境的关系，
// 再按标准的安装代发布流程导出。
func ExportCapturedCMake(ctx context.Context, capture CMakeCapture) (string, error) {
	snapshot := exportSnapshot{opt: Options{Root: capture.Project, CacheDir: capture.Cache, Tools: capture.Toolchain},
		protected: []string{capture.Project, capture.Prefix, capture.Environment}}
	base, err := snapshot.destination(capture.Output)
	if err != nil {
		return "", err
	}
	return publishInstallContext(ctx, base, func(stage string) error {
		return stageCMakeCapture(ctx, stage, capture)
	})
}

// stageCMakeCapture 从已经验证的依赖环境和探测结果重建安装清单，复制目标及可达依赖，
// 最后按 SDK 消费流程复核。
func stageCMakeCapture(ctx context.Context, stage string, capture CMakeCapture) error {
	env, err := envshim.LoadMetadata(capture.Environment)
	if err != nil {
		return err
	}
	if err := envshim.RequireCurrent(capture.Environment, env); err != nil {
		return err
	}
	if _, err := envshim.LoadInstallation(capture.Environment, env); err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(capture.Environment, filepath.FromSlash(envshim.InstallFile)))
	if err != nil {
		return err
	}
	var install exportManifest
	if err := json.Unmarshal(data, &install); err != nil {
		return err
	}
	cxxStandard := capture.Target.CXXStandard
	if cxxStandard == "" {
		cxxStandard = capture.Package.Edition
	}
	component := exportedComponent{Package: capture.Package.Name, Version: capture.Package.Version, ABI: capture.Package.ABI,
		Export: capture.Target.Export, DefaultExport: capture.Target.DefaultExport,
		CompilerOptions: exportedOptions{CPU: capture.Profile.CPU, CStandard: capture.Target.CStandard,
			CXXStandard: cxxStandard, Assertions: capture.Profile.Assertions},
		Interface: exportedInterface{Name: capture.Target.Name, Kind: capture.Kind, Defines: capture.Defines,
			CXX: cxxStandard != "", CXXStandard: model.CXXLevel(cxxStandard)}}
	component.ProfileSettingsSHA256 = prebuiltProfileDigest(capture.Profile)
	if component.Interface.CXX && capture.Kind != "header-only" {
		component.Runtime = "static"
		if capture.Kind == "sharedlib" || capture.Profile.CXXRuntime == "shared" {
			component.Runtime = "shared"
		}
	}
	owner := installOwnerFile{Format: 1}
	origins := make(map[string]string)
	// 在各自的输入根目录内打开普通文件。相同来源可重复登记，
	// 大小写等价的目的路径不能指向不同文件。
	transfer := func(root, from, to string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !exportRelative(from) || !exportRelative(to) {
			return fmt.Errorf("invalid SDK capture path %q or %q", from, to)
		}
		key := strings.ToLower(to)
		identity := filepath.Join(root, filepath.FromSlash(from))
		if original := origins[key]; original != "" {
			if original == identity {
				return nil
			}
			return fmt.Errorf("captured SDK path %q conflicts", to)
		}
		source, err := os.OpenRoot(root)
		if err != nil {
			return err
		}
		defer source.Close()
		in, err := source.Open(filepath.FromSlash(from))
		if err != nil {
			return err
		}
		defer in.Close()
		if info, err := in.Stat(); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("captured SDK file %q must be regular", from)
		}
		name := filepath.Join(stage, filepath.FromSlash(to))
		if err := platform.AtomicWrite(name, exportMetadataMode(), func(w io.Writer) error {
			_, err := io.Copy(w, in)
			return err
		}); err != nil {
			return err
		}
		sum, mode, err := readProduct(name)
		if err != nil {
			return err
		}
		origins[key] = identity
		owner.Files = append(owner.Files, installFile{Path: to, SHA256: sum, Mode: mode})
		return nil
	}
	copyTree := func(root, source, dest string) error {
		if !exportRelative(source) || !exportRelative(dest) {
			return fmt.Errorf("invalid captured SDK directory %q", source)
		}
		directory, err := os.OpenRoot(root)
		if err != nil {
			return err
		}
		defer directory.Close()
		return fs.WalkDir(directory.FS(), source, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			relative := strings.TrimPrefix(name, source+"/")
			return transfer(root, name, path.Join(dest, relative))
		})
	}
	// 为每个包含目录保留独立的编号和顺序，避免把同名头合并到同一个安装目录中。
	for i, dir := range capture.Includes {
		include := path.Join("include", component.Package, component.Interface.Name, fmt.Sprint(i))
		if err := copyTree(capture.Prefix, dir, include); err != nil {
			return err
		}
		component.Interface.IncludeDirs = append(component.Interface.IncludeDirs, include)
	}
	u := &unit{name: component.Interface.Name, kind: capture.Kind}
	main, importLib := outputNames(install.Target, u)
	component.Interface.Library, component.Interface.ImportLibrary = filepath.ToSlash(main), filepath.ToSlash(importLib)
	if main != "" {
		if err := transfer(capture.Prefix, capture.Library, component.Interface.Library); err != nil {
			return err
		}
	}
	if importLib != "" {
		if err := transfer(capture.Prefix, capture.ImportLibrary, component.Interface.ImportLibrary); err != nil {
			return err
		}
	}
	if license := capture.Package.LicenseFile; license != "" {
		dest := path.Join("share/licenses/packages", component.Package, path.Base(license))
		if err := transfer(capture.Project, license, dest); err != nil {
			return err
		}
		component.Licenses = append(component.Licenses, dest)
	}

	// 从已安装组件建立 CMake 目标名到依赖边的映射，展开链接类型占位符并拒绝含义不唯一的别名。
	dependencies := make(map[string]exportedComponent)
	aliases := make(map[string]exportedDependency)
	for _, dep := range install.Components {
		id := dep.Package + "/" + dep.Interface.Name
		dependencies[id] = dep
		edge := exportedDependency{Package: dep.Package, Target: dep.Interface.Name}
		names := []string{"cpx::" + dep.Package + "::" + dep.Interface.Name, dep.Package + "::" + dep.Interface.Name}
		if dep.Export != nil {
			for _, alias := range dep.Export.CMakeTargets {
				names = append(names, strings.ReplaceAll(alias, "{linkage}", strings.TrimSuffix(dep.Interface.Kind, "lib")))
			}
		}
		for _, alias := range names {
			if previous, ok := aliases[alias]; ok && previous != edge {
				return fmt.Errorf("ambiguous captured CMake dependency %q", alias)
			}
			aliases[alias] = edge
		}
	}
	// LINK_ONLY 表示只传递链接需求，归入私有依赖。无法映射的目标须明确报错，避免遗漏链接输入。
	for _, link := range capture.LinkLibraries {
		target, private := link, false
		if dependency, ok := strings.CutPrefix(link, "$<LINK_ONLY:"); ok {
			target, private = strings.TrimSuffix(dependency, ">"), true
		}
		if edge, ok := aliases[target]; ok {
			if private {
				component.Interface.Private = append(component.Interface.Private, edge)
			} else {
				component.Interface.Public = append(component.Interface.Public, edge)
			}
			continue
		}
		if target == "Threads::Threads" {
			if model.OSForTarget(install.Target) == "linux" {
				component.Interface.SystemLibraries = append(component.Interface.SystemLibraries, "pthread")
			}
			continue
		}
		return fmt.Errorf("CMAKE_UNSUPPORTED: exported target uses uncaptured link dependency %q", target)
	}

	// 清空原环境的组件列表，从当前目标重新遍历公开和私有依赖，仅带入需要安装的组件及其文件。
	install.Components = nil
	seen := make(map[string]bool)
	var visit func(exportedDependency) error
	visit = func(edge exportedDependency) error {
		id := edge.Package + "/" + edge.Target
		if seen[id] {
			return nil
		}
		dep, ok := dependencies[id]
		if !ok {
			return fmt.Errorf("installed dependency %s is missing", id)
		}
		seen[id] = true
		for _, item := range slices.Concat(dep.Interface.Public, dep.Interface.Private) {
			if err := visit(item); err != nil {
				return err
			}
		}
		dep.Interface.IncludeDirs = slices.Clone(dep.Interface.IncludeDirs)
		for i, dir := range dep.Interface.IncludeDirs {
			dest := "include/" + strings.TrimPrefix(dir, "pkgs/")
			if err := copyTree(capture.Environment, dir, dest); err != nil {
				return err
			}
			dep.Interface.IncludeDirs[i] = dest
		}
		for _, file := range slices.Concat([]string{dep.Interface.Library, dep.Interface.ImportLibrary}, dep.Licenses, dep.RuntimeFiles) {
			if file != "" {
				if err := transfer(capture.Environment, file, file); err != nil {
					return err
				}
			}
		}
		for _, module := range dep.Modules {
			if err := transfer(capture.Environment, module.Source, module.Source); err != nil {
				return err
			}
		}
		install.Components = append(install.Components, dep)
		return nil
	}
	for _, dep := range slices.Concat(component.Interface.Public, component.Interface.Private) {
		if err := visit(dep); err != nil {
			return err
		}
	}
	install.Components = append(install.Components, component)
	slices.SortFunc(install.Components, func(a, b exportedComponent) int {
		return strings.Compare(a.Package+"/"+a.Interface.Name, b.Package+"/"+b.Interface.Name)
	})
	write := func(name string, body []byte) error {
		if err := platform.WriteFile(filepath.Join(stage, filepath.FromSlash(name)), body, exportMetadataMode()); err != nil {
			return err
		}
		owner.Files = append(owner.Files, installFile{Path: name, SHA256: digest(string(body)), Mode: exportMetadataMode()})
		return nil
	}
	manifest, err := json.MarshalIndent(install, "", "  ")
	if err != nil {
		return err
	}
	manifest = append(manifest, '\n')
	if err := write(envshim.InstallFile, manifest); err != nil {
		return err
	}
	receipt := exportBuildReceipt{Format: 1, InstallationSHA256: digest(string(manifest)), Target: install.Target,
		Profile: install.Profile, Toolchain: install.Toolchain, CompilerTarget: install.CompilerTarget}
	for _, step := range []string{"configure", "build", "install", "probe"} {
		action := exportAction{Component: component.Package + "/" + component.Interface.Name, Kind: "cmake-" + step,
			ToolID: capture.CMakeID, Directory: "/cpx/workspace"}
		if step == "configure" {
			action.Arguments = capture.ConfigureArguments
		}
		receipt.Actions = append(receipt.Actions, action)
	}
	body, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	if err := write(exportReceiptPath, append(body, '\n')); err != nil {
		return err
	}
	if err := write("lib/cmake/cpx/cpxConfig.cmake", cmakeConfig); err != nil {
		return err
	}
	var adapters envshim.Installation
	if err := json.Unmarshal(manifest, &adapters); err != nil {
		return err
	}
	if err := sdkglue.Generate(adapters.Components, func(name, text string) error {
		return write("lib/"+name, []byte(text))
	}); err != nil {
		return err
	}
	if err := writeInstallOwner(stage, owner); err != nil {
		return err
	}
	// 对写出的内容重新读取清单与构建记录，再检查库格式及运行时依赖是否齐全。
	verified, err := sdk.LoadWithReceipt(ctx, stage, "", nil)
	if err != nil {
		return err
	}
	var images []prebuiltImage
	for _, id := range append(slices.Sorted(maps.Keys(seen)), component.Package+"/"+component.Interface.Name) {
		sdkComponent := &prebuiltUnit{sdk: verified, component: verified.Components[id]}
		dynamic, err := inspectPrebuiltComponent(ctx, install.Target, sdkComponent)
		if err != nil {
			return err
		}
		images = append(images, dynamic...)
	}
	return verifyPrebuiltRuntimeClosure(capture.Toolchain, &plan{}, nil, images)
}
