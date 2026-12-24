package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"kaede/internal/actioncache"
	"kaede/internal/platform"
	"kaede/internal/registry"
)

// generatedPath 是生成目录在动作键中的逻辑前缀，不随工作区或缓存目录移动。
const generatedPath = "/cpx-generated/"

// syntheticSource 描述由包含列表合成的翻译单元，保留它独有的宏和参与缓存计算的生成设置。
type syntheticSource struct {
	file     string
	defines  []string
	settings []actioncache.Setting
	root     actioncache.ImmutableRoot
}

// mappedInput 记录映射头的原始位置与快照摘要，以便校验生成后源文件是否发生变化。
type mappedInput struct {
	dir, relative, checksum string
}

// generatedInputs 汇总一批计划使用的生成目录、输入复核回调和目录租约，
// 生命周期延续到消费方验证结束。
type generatedInputs struct {
	inputs   []mappedInput
	checks   []func(context.Context) error
	roots    []actioncache.ImmutableRoot
	releases []func() error
}

// close 按逆序释放各生成目录的租约并合并错误，允许没有生成任务时直接调用。
func (g *generatedInputs) close() (err error) {
	if g != nil {
		for _, release := range slices.Backward(g.releases) {
			err = errors.Join(err, release())
		}
	}
	return err
}

// readMappedHeader 在包目录约束下读取映射头，打开前后都要求是普通文件。
func readMappedHeader(dir, relative string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	relative = filepath.FromSlash(relative)
	info, err := root.Stat(relative)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("mapped header %q is not a regular file", relative)
	}
	f, err := root.Open(relative)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("mapped header %q is not a regular file", relative)
	}
	return io.ReadAll(f)
}

// checkSources 对比原始映射头的摘要，再运行声明式生成器登记的输入检查。
func (g *generatedInputs) checkSources(ctx context.Context) error {
	if g == nil {
		return nil
	}
	for _, input := range g.inputs {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := readMappedHeader(input.dir, input.relative)
		if err != nil {
			return err
		}
		if digest(string(data)) != input.checksum {
			return fmt.Errorf("mapped header %q changed during the build", filepath.Join(input.dir, input.relative))
		}
	}
	for _, check := range g.checks {
		if err := check(ctx); err != nil {
			return err
		}
	}
	return nil
}

// verify 同时检查提供数据的源文件和编译实际使用的生成目录，覆盖两者之间的变更。
func (g *generatedInputs) verify(ctx context.Context) error {
	if err := g.checkSources(ctx); err != nil || g == nil {
		return err
	}
	for _, root := range g.roots {
		if err := registry.VerifyGeneratedTree(ctx, root.Path, root.Digest); err != nil {
			return err
		}
	}
	return nil
}

// prepareGeneratedInputs 按需准备构建所用的映射头、合成源码和声明式生成结果，
// 临时会话结束后仍保留生成目录的租约。
func prepareGeneratedInputs(ctx context.Context, opt Options, work string, plans []*plan, trace *exportTrace) (generated *generatedInputs, resultErr error) {
	var needed bool
	for _, p := range plans {
		for _, u := range p.units {
			needed = needed || len(u.headerMap)+len(u.synthesis)+len(u.generators) != 0
		}
	}
	if !needed {
		return nil, nil
	}
	base := filepath.Join(work, "generated")
	for _, dir := range []string{work, base, filepath.Join(base, "headers"), filepath.Join(base, "sources")} {
		if err := makeBuildDirectory(dir); err != nil {
			return nil, err
		}
	}
	scratch := newNativeStage(work)
	cache, err := actioncache.OpenSession(ctx, opt.CacheDir)
	if err != nil {
		return nil, err
	}
	g := new(generatedInputs)
	defer func() {
		resultErr = errors.Join(resultErr, cache.Close(), scratch.close())
		if resultErr != nil {
			resultErr = errors.Join(resultErr, g.close())
			generated = nil
		}
	}()
	b := executor{opt: opt, stage: scratch.path, scratch: scratch, cache: cache, outputs: new(sync.Map), export: trace}
	type unitIdentity struct{ key, dir string }
	ready := make(map[unitIdentity]*unit)
	for _, p := range plans {
		for _, u := range p.units {
			// 目标键和源码目录都相同的单元可以共享映射头与合成源码，其他生成器仍按各自计划执行。
			if len(u.headerMap)+len(u.synthesis) != 0 {
				key := unitIdentity{u.key, u.dir}
				previous := ready[key]
				if previous == nil {
					if err := b.generateUnit(ctx, p, u, g, base); err != nil {
						return nil, fmt.Errorf("generate inputs for %s: %w", u.key, err)
					}
					ready[key] = u
				} else {
					u.mappedHeaders, u.syntheticSources = previous.mappedHeaders, previous.syntheticSources
					for _, source := range previous.sources {
						if _, synthetic := previous.syntheticSources[source]; synthetic {
							u.sources = append(u.sources, source)
						}
					}
				}
			}
			if len(u.generators) != 0 {
				if err := b.generateDeclared(ctx, p, u, g, base, work); err != nil {
					return nil, fmt.Errorf("generate inputs for %s: %w", u.key, err)
				}
			}
		}
	}
	return g, g.checkSources(ctx)
}

// generateUnit 将公开头映射为指定别名，并从有序的包含列表合成 C 或 C++ 源文件，
// 宏定义留给对应编译动作。
func (b executor) generateUnit(ctx context.Context, p *plan, u *unit, g *generatedInputs, base string) error {
	if len(u.headerMap) != 0 {
		files := make(map[string][]byte, len(u.headerMap))
		var inputs []actioncache.Input
		var settings []actioncache.Setting
		check := new(generatedInputs)
		for _, alias := range slices.Sorted(maps.Keys(u.headerMap)) {
			if err := ctx.Err(); err != nil {
				return err
			}
			relative := u.headerMap[alias]
			data, err := readMappedHeader(u.dir, relative)
			if err != nil {
				return fmt.Errorf("map %q to %q: %w", alias, relative, err)
			}
			checksum := digest(string(data))
			files[alias] = data
			check.inputs = append(check.inputs, mappedInput{u.dir, relative, checksum})
			inputs = append(inputs, actioncache.Input{Path: filepath.Join(u.dir, filepath.FromSlash(relative)), Kind: "mapped-header-source"})
			settings = append(settings,
				actioncache.Setting{Name: "public-header-map.source." + alias, Value: relative},
				actioncache.Setting{Name: "public-header-map.sha256." + alias, Value: checksum})
		}
		var err error
		u.mappedHeaders, err = b.generateFiles(ctx, p, u, g, base, "headers", "public-header-map", "headers", files, inputs, settings, check.checkSources)
		if err != nil {
			return err
		}
		g.inputs = append(g.inputs, check.inputs...)
	}
	u.syntheticSources = make(map[string]syntheticSource, len(u.synthesis))
	for _, declaration := range u.synthesis {
		file := declaration.Name + ".c"
		if declaration.Language == "c++" {
			file += "pp"
		}
		var content strings.Builder
		for _, include := range declaration.Includes {
			fmt.Fprintf(&content, "#include \"%s\"\n", include)
		}
		data := []byte(content.String())
		settings := []actioncache.Setting{
			{Name: "synthesize.name", Value: declaration.Name},
			{Name: "synthesize.language", Value: declaration.Language},
			{Name: "synthesize.source-sha256", Value: digest(string(data))},
		}
		for _, define := range declaration.Defines {
			settings = append(settings, actioncache.Setting{Name: "synthesize.define", Value: define})
		}
		for _, include := range declaration.Includes {
			settings = append(settings, actioncache.Setting{Name: "synthesize.include", Value: include})
		}
		root, err := b.generateFiles(ctx, p, u, g, base, "sources", "synthesize", declaration.Name,
			map[string][]byte{file: data}, nil, settings, nil)
		if err != nil {
			return err
		}
		source := filepath.Join(root.Path, file)
		u.syntheticSources[source] = syntheticSource{file: file, defines: declaration.Defines, settings: settings, root: root}
		u.sources = append(u.sources, source)
	}
	return nil
}

// generateFiles 把预先计算的映射或合成结果登记为可跟踪的动作，
// 核对返回产物后再写入按内容寻址的目录。
func (b executor) generateFiles(ctx context.Context, p *plan, u *unit, g *generatedInputs, base, group, kind, name string,
	files map[string][]byte, inputs []actioncache.Input, settings []actioncache.Setting, check func(context.Context) error) (actioncache.ImmutableRoot, error) {
	a := b.action("cpx/"+kind, kind, name, p, u, []string{name})
	a.ToolID = "cpx-generated-inputs/v1"
	a.Settings, a.Inputs = settings, inputs
	a.Features, a.ImmutableRoots = nil, nil
	if len(inputs) != 0 && u.sourceTreeSHA256 != "" {
		a.ImmutableRoots = []actioncache.ImmutableRoot{{
			Path: u.dir, Digest: u.sourceTreeSHA256, LogicalPath: actioncache.DependencyPath + u.sourceTreeSHA256,
		}}
	}
	a.StagingRoot, a.RequireTracked = b.stage, true
	names := slices.Sorted(maps.Keys(files))
	destination := filepath.Join(b.stage, "inputs", storageStem(u), kind, name)
	for _, file := range names {
		a.Outputs = append(a.Outputs, filepath.Join(destination, filepath.FromSlash(file)))
	}
	a.Execute = func(ctx context.Context, outputs []string, _ string) error {
		if check != nil {
			if err := check(ctx); err != nil {
				return err
			}
		}
		for i, file := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := platform.WriteFile(outputs[i], files[file], 0o644); err != nil {
				return err
			}
		}
		return nil
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return actioncache.ImmutableRoot{}, err
	}
	// 生成内容已在内存中确定，即使命中缓存也逐项比对，避免把不匹配的结果交给编译器。
	for i, file := range names {
		if len(result.Artifacts) != len(names) || result.Artifacts[i] == nil || result.Artifacts[i].Digest() != "sha256:"+digest(string(files[file])) {
			return actioncache.ImmutableRoot{}, fmt.Errorf("ARTIFACT_UNTRUSTED: generated output %q does not match its inputs", file)
		}
	}
	if check != nil {
		if err := check(ctx); err != nil {
			return actioncache.ImmutableRoot{}, err
		}
	}
	directory, checksum, release, err := registry.MaterializeGeneratedTree(ctx, filepath.Join(base, group), files)
	if err != nil {
		return actioncache.ImmutableRoot{}, err
	}
	g.releases = append(g.releases, release)
	root := actioncache.ImmutableRoot{Path: directory, Digest: checksum, LogicalPath: generatedPath + group + "/" + checksum}
	g.roots = append(g.roots, root)
	return root, nil
}
