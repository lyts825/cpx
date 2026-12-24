package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
	"github.com/pelletier/go-toml/v2"
)

// ProjectDraft 保存项目清单、转换后的配方及过滤后的源码目录快照，
// 暂存目录的生命周期由调用方管理。
type ProjectDraft struct {
	Manifest       *model.Manifest
	Recipe, Source string
}

// ProjectOutputPath 解析发布目标已存在的路径部分，并保留待创建的后缀，
// 便于在创建前检查与输入目录的重叠。
func ProjectOutputPath(output string) (string, error) {
	return canonicalMissingPath(output)
}

// StageProjectDraft 读取工程清单并生成可发布配方，
// 按包的包含和排除规则把源码单独复制到暂存目录，不改动原工程。
func StageProjectDraft(ctx context.Context, dir, stage string, shared map[string]model.Dependency) (ProjectDraft, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return ProjectDraft{}, err
	}
	defer root.Close()
	manifest, err := boundedPatchFile(dir, "kaede.toml", 1<<20)
	if err != nil {
		return ProjectDraft{}, err
	}
	m, err := model.ParseManifest(manifest)
	if err != nil {
		return ProjectDraft{}, fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	port, err := projectPort(manifest, m, shared)
	if err != nil {
		return ProjectDraft{}, fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	draft := ProjectDraft{Manifest: m, Recipe: filepath.Join(stage, "recipe"), Source: filepath.Join(stage, "source")}
	if err := os.Mkdir(draft.Recipe, 0o700); err != nil {
		return ProjectDraft{}, err
	}
	if err := os.WriteFile(filepath.Join(draft.Recipe, "port.toml"), port, 0o600); err != nil {
		return ProjectDraft{}, err
	}
	if err := os.Mkdir(draft.Source, 0o700); err != nil {
		return ProjectDraft{}, err
	}
	if err := copyProjectFiles(ctx, root, draft.Source, m.Package.Include, m.Package.Exclude, nil); err != nil {
		return ProjectDraft{}, err
	}
	return draft, nil
}

// StageConsumerTest 只复制指定消费者测试的 C 或 C++ 翻译单元。
// 头文件搜索路径和宏仍由待测包的公开接口提供。
func StageConsumerTest(ctx context.Context, source, dest string, target model.Target) error {
	if len(target.Sources) == 0 {
		return fmt.Errorf("MANIFEST_INVALID: consumer test %q requires source files", target.Name)
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	return copyProjectFiles(ctx, root, dest, target.Sources, target.Exclude, func(name string) bool {
		return slices.Contains([]string{".c", ".cc", ".cpp", ".cxx", ".c++", ".C"}, path.Ext(name))
	})
}

// StageVerificationRegistry 在目录租约保护下将已有本地仓库复制到私有暂存区，
// 验证用的新包只写入副本。输入未提供或尚不存在时无需复制。
func StageVerificationRegistry(ctx context.Context, input, dest string) (err error) {
	if input == "" {
		return nil
	}
	info, err := os.Lstat(input)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("USAGE: package verification expects a directory registry")
	}
	release, acquired, err := platform.TryDirectoryLease(input)
	if err != nil {
		return err
	}
	if !acquired {
		return fmt.Errorf("WORKSPACE_BUSY: registry %q is in use", input)
	}
	defer func() { err = errors.Join(err, release()) }()
	root, err := os.OpenRoot(input)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return fmt.Errorf("WORKSPACE_CHANGED: registry %q changed while opening", input)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Mkdir(dest, 0o700); err != nil {
		return err
	}
	return copyPort(root.FS(), dest)
}

// projectPort 将工程清单转换为首个可发布的原生配方修订。剔除测试目标，
// 要求至少一个库目标，保留其余目标的原始配置并展开工作区依赖。
func projectPort(data []byte, m *model.Manifest, inherited map[string]model.Dependency) ([]byte, error) {
	if m.Package.Name == "" {
		return nil, fmt.Errorf("select a named library package")
	}
	var raw struct {
		Targets []map[string]any `toml:"targets"`
	}
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if len(raw.Targets) != len(m.Targets) {
		return nil, fmt.Errorf("package target declarations changed while decoding")
	}
	targets := make([]map[string]any, 0, len(m.Targets))
	library := false
	for i, target := range m.Targets {
		if target.Kind == "test" {
			continue
		}
		if err := validatePortableDefines(target.Name, target.PublicDefines); err != nil {
			return nil, err
		}
		for _, p := range target.Platform {
			if err := validatePortableDefines(target.Name, p.PublicDefines); err != nil {
				return nil, err
			}
		}
		targets = append(targets, raw.Targets[i])
		library = library || model.LibraryTarget(target.Kind)
	}
	if !library {
		return nil, fmt.Errorf("package %q has no library targets", m.Package.Name)
	}
	deps, err := projectDependencies(m.Dependencies, inherited)
	if err != nil {
		return nil, err
	}
	buildDeps, err := projectDependencies(m.BuildDependencies, inherited)
	if err != nil {
		return nil, err
	}
	// 复制特性列表后再清理指向未发布依赖的引用，不能连带改写解析得到的原工程清单。
	features := maps.Clone(m.Features)
	for feature, values := range features {
		features[feature] = slices.DeleteFunc(slices.Clone(values), func(value string) bool {
			name, reference := strings.CutPrefix(value, "dep:")
			if !reference {
				name, _, reference = strings.Cut(value, "/")
			}
			_, normal := deps[name]
			_, build := buildDeps[name]
			return reference && !normal && !build
		})
	}
	pkg := m.Package
	document := struct {
		Format             int                         `toml:"format"`
		Port               model.Port                  `toml:"port"`
		Build              model.Build                 `toml:"build"`
		Targets            []map[string]any            `toml:"targets"`
		Dependencies       map[string]model.Dependency `toml:"dependencies,omitempty"`
		BuildDependencies  map[string]model.Dependency `toml:"build-dependencies,omitempty"`
		PairedDependencies map[string]string           `toml:"paired-dependencies,omitempty"`
		Features           map[string][]string         `toml:"features,omitempty"`
		MutexFeatures      [][]string                  `toml:"mutex-features,omitempty"`
		Supports           []map[string]string         `toml:"supports,omitempty"`
	}{
		Format: 1, Port: model.Port{Name: pkg.Name, Version: pkg.Version, Revision: 1,
			Edition: pkg.Edition, ABI: pkg.ABI, License: pkg.License, LicenseFile: pkg.LicenseFile,
			Description: pkg.Description, Repository: pkg.Repository},
		Build: model.Build{Driver: "native"}, Targets: targets, Dependencies: deps, BuildDependencies: buildDeps,
		PairedDependencies: m.PairedDependencies, Features: features, MutexFeatures: m.MutexFeatures, Supports: m.Supports,
	}
	return toml.Marshal(document)
}

// projectDependencies 将继承的依赖转换成独立声明。
// 本地路径只有同时声明版本时才能移除路径并发布，私有 SDK 前缀不能进入公开配方。
func projectDependencies(deps, inherited map[string]model.Dependency) (map[string]model.Dependency, error) {
	result := make(map[string]model.Dependency, len(deps))
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		d := deps[name]
		if d.Workspace {
			shared, ok := inherited[name]
			if !ok {
				return nil, fmt.Errorf("dependency %q is missing from workspace.dependencies", name)
			}
			d = model.InheritDependency(d, shared)
			d.Workspace = false
		}
		if d.Path != "" && d.Version == "" {
			return nil, fmt.Errorf("dependency %q requires a version to publish a local path", name)
		}
		if d.Prefix != "" {
			return nil, fmt.Errorf("dependency %q uses a private SDK prefix", name)
		}
		d.Path = ""
		result[name] = d
	}
	return result, nil
}

// validatePortableDefines 检查公开宏值是否含 Unix、Windows 盘符或 UNC 形式的绝对路径，
// 避免消费方继承发布机本地位置。
func validatePortableDefines(target string, defines []string) error {
	for _, define := range defines {
		_, value, _ := strings.Cut(define, "=")
		value = strings.Trim(strings.TrimSpace(value), "\"'")
		windows := len(value) >= 3 && value[1] == ':' && (value[2] == '/' || value[2] == '\\')
		if windows || strings.HasPrefix(value, "/") || strings.HasPrefix(value, `\\`) {
			return fmt.Errorf("target %q has a public define with an absolute path", target)
		}
	}
	return nil
}

// copyProjectFiles 在工程根内先排除版本库和构建状态，再应用排除、包含与额外类型过滤。
// 仅复制名称可移植的常规文件。
func copyProjectFiles(ctx context.Context, root *os.Root, dest string, include, exclude []string, accept func(string) bool) error {
	matches := func(patterns []string, name string) bool {
		parts := strings.Split(name, "/")
		return slices.ContainsFunc(patterns, func(pattern string) bool {
			return platform.MatchPathGlob(strings.Split(path.Clean(pattern), "/"), parts)
		})
	}
	return fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		switch strings.ToLower(path.Base(name)) {
		case ".kaede", ".git", ".hg", ".svn", "build", "dist", "kaede.toml", "kaede.lock":
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if matches(exclude, name) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() || len(include) != 0 && !matches(include, name) || accept != nil && !accept(name) {
			return nil
		}
		if !portablePath(name) || !entry.Type().IsRegular() {
			return fmt.Errorf("MANIFEST_INVALID: package file %q must be a portable regular file", name)
		}
		realName := filepath.FromSlash(name)
		in, err := root.Open(realName)
		if err != nil {
			return err
		}
		defer in.Close()
		info, err := in.Stat()
		if err != nil {
			return err
		}
		recorded, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || !os.SameFile(info, recorded) {
			return fmt.Errorf("WORKSPACE_CHANGED: %s changed during packaging", name)
		}
		outPath := filepath.Join(dest, realName)
		if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
			return err
		}
		out, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if err != nil {
			return err
		}
		copied, copyErr := io.Copy(out, contextReader{ctx, in})
		if err := errors.Join(copyErr, out.Close()); err != nil {
			return err
		}
		// 复制完成后重新核对路径身份、字节数、大小与修改时间，
		// 拒绝把检测到的并发改动混入本次发布快照。
		after, err := root.Lstat(realName)
		if err != nil || !os.SameFile(info, after) || copied != info.Size() ||
			after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
			return fmt.Errorf("WORKSPACE_CHANGED: %s changed during packaging", name)
		}
		return nil
	})
}
