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
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/registry"
	"kaede/internal/wasigen"
)

// maxGeneratorFile 限制单个声明输入或输出的字节数，读取时多检查一个字节以发现超限。
const maxGeneratorFile = 16 << 20

// maxGeneratorFiles 限制一组输入或一组输出的累计大小，避免多个小文件绕过单文件预算。
const maxGeneratorFiles = 64 << 20

// generatedGroup 保存一个生成器的输出树与头文件清单。public 决定哪些生成目录对依赖方可见。
type generatedGroup struct {
	name    string
	root    actioncache.ImmutableRoot
	headers []string
	public  bool
	ide     *ideGeneratorAction
}

// generatedSource 把生成源码关联到生成器和组内相对路径，使对象命名不依赖临时目录。
type generatedSource struct {
	generator, relative string
	root                actioncache.ImmutableRoot
}

// generatorRead 保留本次生成所用的输入快照。执行时消费 data，
// 后续通过原路径和 checksum 复核。
type generatorRead struct {
	directory, relative string
	data                []byte
	checksum            string
	root                actioncache.ImmutableRoot
}

// generatorInvocation 将原生工具及其声明中的文件名绑定到本次调用的私有输入、输出路径。
type generatorInvocation struct {
	declaration     model.Generator
	inputs, outputs map[string]string
	directory       string
	tool            *nativeGeneratorTool
}

// readGeneratorFile 限定在指定目录内逐级检查文件类型。打开后再次确认文件身份，
// 并对实际读取量设上限。
func readGeneratorFile(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	name = filepath.FromSlash(name)
	for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
		info, err := root.Lstat(parent)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("generator file parent %q is not an ordinary directory", parent)
		}
	}
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxGeneratorFile {
		return nil, fmt.Errorf("%q must be a regular file of at most %d bytes", name, maxGeneratorFile)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%q changed while opening", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGeneratorFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxGeneratorFile {
		return nil, fmt.Errorf("%q exceeds %d bytes", name, maxGeneratorFile)
	}
	return data, nil
}

// snapshotGeneratorRead 一次读取输入并计算摘要，
// 确保生成器消费的数据与缓存记录的输入来自同一快照。
func snapshotGeneratorRead(dir, name string, root actioncache.ImmutableRoot) (generatorRead, error) {
	data, err := readGeneratorFile(dir, name)
	if err != nil {
		return generatorRead{}, fmt.Errorf("read generator input %q: %w", filepath.Join(dir, filepath.FromSlash(name)), err)
	}
	return generatorRead{directory: dir, relative: name, data: data, checksum: digest(string(data)), root: root}, nil
}

// check 从原目录重读输入，若内容与生成时不同则阻止发布。
func (read generatorRead) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := readGeneratorFile(read.directory, read.relative)
	if err != nil {
		return err
	}
	if digest(string(data)) != read.checksum {
		return fmt.Errorf("generator input %q changed during the build", filepath.Join(read.directory, filepath.FromSlash(read.relative)))
	}
	return nil
}

// sourceGeneratorRoot 仅为带有树摘要的源码目录建立稳定映射，缺少摘要时保留逐文件追踪。
func sourceGeneratorRoot(directory, checksum string) actioncache.ImmutableRoot {
	if checksum == "" {
		return actioncache.ImmutableRoot{}
	}
	return actioncache.ImmutableRoot{Path: directory, Digest: checksum, LogicalPath: actioncache.DependencyPath + checksum}
}

// generateDeclared 按生成器依赖顺序执行声明，将已有输出提供给后续生成器，
// 并把可编译的文件加入单元源列表。
func (b executor) generateDeclared(ctx context.Context, p *plan, u *unit, all *generatedInputs, base, work string) error {
	ordered, err := model.OrderGenerators(u.generators)
	if err != nil {
		return err
	}
	produced := make(map[string]actioncache.ImmutableRoot)
	producerDigests := make(map[string]string)
	u.generatedSources = make(map[string]generatedSource)
	for _, declaration := range ordered {
		group, err := b.generateDeclaredAction(ctx, p, u, all, declaration, produced, producerDigests, base, work)
		if err != nil {
			return fmt.Errorf("generator %s: %w", declaration.Name, err)
		}
		u.generatedGroups = append(u.generatedGroups, group)
		producerDigests[declaration.Name] = group.root.Digest
		for _, name := range declaration.Outputs {
			produced[name] = group.root
			if model.GeneratedSource(name) {
				filename := filepath.Join(group.root.Path, filepath.FromSlash(name))
				u.sources = append(u.sources, filename)
				u.generatedSources[filename] = generatedSource{declaration.Name, name, group.root}
			}
		}
	}
	return nil
}

// generateDeclaredAction 将一次生成声明转换为构建动作，跟踪上游摘要和输入快照，
// 最终把结果固定为可供编译的目录树。
func (b executor) generateDeclaredAction(ctx context.Context, p *plan, u *unit, all *generatedInputs, generator model.Generator,
	produced map[string]actioncache.ImmutableRoot, producerDigests map[string]string, base, work string) (generatedGroup, error) {
	if err := ctx.Err(); err != nil {
		return generatedGroup{}, err
	}
	if generator.Kind == assetsGenerator {
		if err := expandEmbeddedAssets(ctx, u, &generator); err != nil {
			return generatedGroup{}, err
		}
	}
	settings, err := json.Marshal(generator)
	if err != nil {
		return generatedGroup{}, err
	}
	a := b.action("cpx/"+generator.Kind, "generate", "generate/"+generator.Name, p, u, generator.Args)
	a.ToolID = "cpx-generate/v1"
	a.Settings = append(a.Settings, actioncache.Setting{Name: "generate.declaration", Value: string(settings)})
	a.StagingRoot, a.RequireTracked, a.ImmutableRoots = b.stage, true, nil
	// 即使只声明了顺序依赖，也让生产方的输出树摘要参与下游动作键计算。
	for _, name := range generator.DependsOn {
		a.Settings = append(a.Settings, actioncache.Setting{Name: "generate.producer." + name, Value: producerDigests[name]})
	}
	variables := maps.Clone(generator.Variables)
	if generator.Kind == "template" {
		if variables == nil {
			variables = make(map[string]string)
		}
		for _, variable := range []actioncache.Setting{{Name: "PACKAGE_NAME", Value: u.pkg}, {Name: "PACKAGE_VERSION", Value: u.packageVersion},
			{Name: "TARGET", Value: b.opt.Target}, {Name: "PROFILE", Value: p.profile.Name}} {
			variables[variable.Name] = variable.Value
			a.Settings = append(a.Settings, variable)
		}
	}
	var tool *nativeGeneratorTool
	if generator.Kind == "tool" {
		if !b.opt.AllowNativeTools {
			return generatedGroup{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator %q requires --allow-native-tools", generator.Tool)
		}
		tool, err = prepareNativeGeneratorTool(ctx, p.graph, u.nodeID, generator.Tool, b.opt, work)
		if err != nil {
			return generatedGroup{}, err
		}
		a.ToolID = "cpx-native-generate/v1/" + b.opt.Tools.ID
		a.Inputs = append(a.Inputs, tool.inputs...)
		// 文件和网络沙箱仍允许原生程序观察时钟或随机性。工具每次都运行，下游可复用经校验的输出。
		a.RequireTracked, a.DeferOutputs = false, false
		a.UncachedReason = "native generator can observe the host clock or randomness and must execute again"
	}
	var reads []generatorRead
	var module []byte
	if generator.Kind == "wasi" {
		read, err := readGeneratorModule(p, u, generator)
		if err != nil {
			return generatedGroup{}, err
		}
		module = read.data
		reads = append(reads, read)
		addGeneratorInput(&a, "wasi-module", read)
		a.ToolID = wasigen.PolicyVersion
	}
	inputs := make(map[string][]byte, len(generator.Inputs))
	var total int
	for _, name := range generator.Inputs {
		dir := u.dir
		root := sourceGeneratorRoot(dir, u.sourceTreeSHA256)
		// 前序生成器声明的输出在对应的结果树中读取，不能误用包目录下的同名文件。
		if prior, ok := produced[name]; ok {
			dir, root = prior.Path, prior
		}
		read, err := snapshotGeneratorRead(dir, name, root)
		if err != nil {
			return generatedGroup{}, err
		}
		total += len(read.data)
		if total > maxGeneratorFiles {
			return generatedGroup{}, fmt.Errorf("combined generator inputs exceed %d bytes", maxGeneratorFiles)
		}
		inputs[name] = read.data
		reads = append(reads, read)
		addGeneratorInput(&a, "generator-input", read)
	}
	a.ImmutableRoots = unique(a.ImmutableRoots)
	check := func(ctx context.Context) error {
		for _, read := range reads {
			if err := read.check(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	for _, name := range generator.Outputs {
		a.Outputs = append(a.Outputs, filepath.Join(b.stage, "declared", storageStem(u), generator.Name, filepath.FromSlash(name)))
	}
	a.Execute = func(ctx context.Context, outputs []string, _ string) error {
		if err := check(ctx); err != nil {
			return err
		}
		files, err := runDeclaredGenerator(ctx, generator, variables, inputs, module, tool, outputs)
		if err != nil {
			return err
		}
		return writeGeneratorResults(ctx, generator.Outputs, outputs, files)
	}
	// 缓存命中会跳过 Execute，必须在动作外侧也复核本次快照。
	if err := check(ctx); err != nil {
		return generatedGroup{}, err
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return generatedGroup{}, err
	}
	if err := check(ctx); err != nil {
		return generatedGroup{}, err
	}
	// 命中时可能尚未创建暂存目录，恢复延迟产物前需显式准备。
	if err := b.scratch.prepare(); err != nil {
		return generatedGroup{}, err
	}
	files, err := recoverGeneratorResults(ctx, generator.Outputs, a.Outputs, result, a.DeferOutputs)
	if err != nil {
		return generatedGroup{}, err
	}
	if len(reads) != 0 {
		// 构建结束前的复核只依赖路径和摘要，及时释放输入字节避免长时间占用内存。
		for i := range reads {
			reads[i].data = nil
		}
		all.checks = append(all.checks, check)
	}
	group, err := b.sealGeneratorResults(ctx, u, all, base, generator, files)
	if err == nil && b.opt.SyncOnly {
		group.ide, err = recordIDEGenerator(a, result, generator, group.root, files)
	}
	return group, err
}

// addGeneratorInput 将预期摘要同时绑定到文件输入和声明中的相对名称，
// 目录有可信身份时一并登记。
func addGeneratorInput(a *actioncache.Action, kind string, read generatorRead) {
	name := filepath.Join(read.directory, filepath.FromSlash(read.relative))
	a.Inputs = append(a.Inputs, actioncache.Input{Kind: kind, Path: name, ExpectedSHA256: read.checksum})
	a.Settings = append(a.Settings, actioncache.Setting{Name: "generate." + kind + ".sha256." + read.relative, Value: read.checksum})
	if read.root.Path != "" {
		a.ImmutableRoots = append(a.ImmutableRoots, read.root)
	}
}

// readGeneratorModule 从声明包或唯一匹配的宿主构建依赖读取 WASI 模块，
// 拒绝来源不明或仅有预编译产物的依赖。
func readGeneratorModule(p *plan, u *unit, generator model.Generator) (generatorRead, error) {
	directory, digest := u.dir, u.sourceTreeSHA256
	if generator.Tool != "" {
		node := p.graph.Nodes[u.nodeID]
		var module *model.Node
		if node != nil {
			for _, edge := range node.Deps {
				if edge.BuildOnly && edge.Context == "host" && edge.Name == generator.Tool {
					if module != nil {
						return generatorRead{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: ambiguous WASI build dependency %q", generator.Tool)
					}
					module = p.graph.Nodes[edge.ID]
				}
			}
		}
		if module == nil || module.Dir == "" || module.Prebuilt != nil {
			return generatorRead{}, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: unresolved WASI build dependency %q", generator.Tool)
		}
		directory = module.Dir
		digest = ""
		if module.SourceTreeImmutable {
			digest = module.SourceTreeSHA256
		}
	}
	return snapshotGeneratorRead(directory, generator.Module, sourceGeneratorRoot(directory, digest))
}

// runDeclaredGenerator 根据声明类型选择生成方式。WASI 参数中的文件引用转换为客体内路径，
// 原生工具使用独立工作区。
func runDeclaredGenerator(ctx context.Context, g model.Generator, variables map[string]string, inputs map[string][]byte,
	module []byte, tool *nativeGeneratorTool, paths []string) (map[string][]byte, error) {
	switch g.Kind {
	case infoGenerator:
		return map[string][]byte{g.Outputs[0]: []byte(variables["header"])}, nil
	case assetsGenerator:
		header, err := renderAssets(ctx, g, inputs)
		return map[string][]byte{g.Outputs[0]: header}, err
	case "embed":
		value, err := renderEmbedded(g, inputs[g.Inputs[0]])
		return map[string][]byte{g.Outputs[0]: value}, err
	case "template":
		value, err := renderGeneratorTemplate(inputs[g.Inputs[0]], variables)
		return map[string][]byte{g.Outputs[0]: value}, err
	case "wasi":
		args := make([]string, len(g.Args))
		for i, arg := range g.Args {
			kind, name, reference := model.GeneratorArgument(arg)
			if reference {
				arg = path.Join("/", strings.TrimSuffix(kind, "put"), name)
			}
			args[i] = arg
		}
		return wasigen.Run(ctx, module, args, inputs, g.Outputs)
	case "tool":
		return executeNativeDeclaration(ctx, g, inputs, tool, filepath.Dir(filepath.Dir(paths[0])))
	default:
		return nil, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: generator kind %q", g.Kind)
	}
}

// executeNativeDeclaration 将输入快照写进只读文件，按声明预建输出目录，
// 执行后从输出树重新取回文件内容。
func executeNativeDeclaration(ctx context.Context, declaration model.Generator, inputs map[string][]byte, tool *nativeGeneratorTool, work string) (map[string][]byte, error) {
	dir := filepath.Join(work, "generator")
	invocation := generatorInvocation{declaration: declaration, directory: dir, tool: tool,
		inputs: make(map[string]string, len(inputs)), outputs: make(map[string]string, len(declaration.Outputs))}
	for _, group := range []string{"in", "out"} {
		if err := os.MkdirAll(filepath.Join(dir, group), 0o755); err != nil {
			return nil, err
		}
	}
	for _, name := range declaration.Inputs {
		file := filepath.Join(dir, "in", filepath.FromSlash(name))
		if err := platform.WriteFile(file, inputs[name], 0o444); err != nil {
			return nil, err
		}
		invocation.inputs[name] = file
	}
	for _, name := range declaration.Outputs {
		file := filepath.Join(dir, "out", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return nil, err
		}
		invocation.outputs[name] = file
	}
	if err := runNativeGenerator(ctx, invocation); err != nil {
		return nil, err
	}
	return readGeneratorResults(filepath.Join(dir, "out"), declaration.Outputs)
}

// readGeneratorResults 先遍历目录排除未声明条目和异常文件类型，再逐一读取声明项，
// 以便发现缺失的输出。
func readGeneratorResults(dir string, outputs []string) (map[string][]byte, error) {
	paths := map[string]bool{".": true}
	for _, name := range outputs {
		paths[name] = false
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			paths[parent] = true
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		isDir, declared := paths[name]
		if declared && (isDir && entry.IsDir() || !isDir && entry.Type().IsRegular()) {
			return nil
		}
		return fmt.Errorf("generator wrote an undeclared or non-regular output %q", name)
	})
	if err != nil {
		return nil, err
	}
	return readBoundedOutputs(outputs, func(index int, name string) ([]byte, error) { return readGeneratorFile(dir, name) })
}

// readBoundedOutputs 按声明顺序读取每个结果，
// 对直接生成和缓存恢复的文件施加相同的单项与总量限制。
func readBoundedOutputs(outputs []string, read func(int, string) ([]byte, error)) (map[string][]byte, error) {
	files := make(map[string][]byte, len(outputs))
	total := 0
	for i, name := range outputs {
		data, err := read(i, name)
		if err != nil {
			return nil, fmt.Errorf("read generator output %q: %w", name, err)
		}
		total += len(data)
		if len(data) > maxGeneratorFile || total > maxGeneratorFiles {
			return nil, fmt.Errorf("generator output %q exceeds the file or total size limit", name)
		}
		files[name] = data
	}
	return files, nil
}

// writeGeneratorResults 检查输出数量、名称和大小，按声明顺序映射到动作分配的目标路径。
func writeGeneratorResults(ctx context.Context, outputs, destinations []string, files map[string][]byte) error {
	if len(files) != len(outputs) {
		return fmt.Errorf("generator returned an unexpected number of output files")
	}
	total := 0
	for i, name := range outputs {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, present := files[name]
		if !present {
			return fmt.Errorf("generator did not produce %q", name)
		}
		total += len(data)
		if len(data) > maxGeneratorFile || total > maxGeneratorFiles {
			return fmt.Errorf("generator output %q exceeds the file or total size limit", name)
		}
		if err := platform.WriteFile(destinations[i], data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// recoverGeneratorResults 对延迟返回的产物先写入再核验摘要，
// 直接执行的工具则读取其已写出的受限文件。
func recoverGeneratorResults(ctx context.Context, outputs, paths []string, result actioncache.Result, cached bool) (map[string][]byte, error) {
	if cached && len(result.Artifacts) != len(outputs) {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: generator cache returned an incorrect number of files")
	}
	return readBoundedOutputs(outputs, func(i int, _ string) ([]byte, error) {
		output := paths[i]
		if cached {
			if err := result.Artifacts[i].Materialize(ctx, output); err != nil {
				return nil, err
			}
		}
		data, err := readGeneratorFile(filepath.Dir(output), filepath.Base(output))
		if err == nil && cached && "sha256:"+digest(string(data)) != result.Artifacts[i].Digest() {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: staged generator output changed after materialization")
		}
		return data, err
	})
}

// sealGeneratorResults 按内容固定输出树并将释放函数交给本次构建，
// 单独记录头文件供编译和导出使用。
func (b executor) sealGeneratorResults(ctx context.Context, u *unit, all *generatedInputs, base string, generator model.Generator, files map[string][]byte) (generatedGroup, error) {
	directory, checksum, release, err := registry.MaterializeGeneratedTree(ctx, filepath.Join(base, "actions"), files)
	if err != nil {
		return generatedGroup{}, err
	}
	group := generatedGroup{name: generator.Name, public: generator.Public,
		root: actioncache.ImmutableRoot{Path: directory, Digest: checksum, LogicalPath: generatedPath + "actions/" + checksum}}
	all.roots = append(all.roots, group.root)
	all.releases = append(all.releases, release)
	for _, name := range generator.Outputs {
		if model.GeneratedHeader(name) {
			group.headers = append(group.headers, name)
			if b.export != nil {
				b.export.recordDeclaredHeader(u, group, name, digest(string(files[name])))
			}
		}
	}
	return group, nil
}
