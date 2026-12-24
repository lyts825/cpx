package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// executor 保存一次构建共享的工具环境、输入快照和缓存会话。
// 各任务按值复制执行器，借助 outputs 在不同任务间传递尚未写到磁盘的产物。
type executor struct {
	opt             Options
	stage           string
	env             []string
	snapshot        *actioncache.SearchSnapshot
	scratch         *nativeStage
	cache           *actioncache.Session
	outputs         *sync.Map
	export          *exportTrace
	modulesPrepared bool
}

// logical 按目标平台、配置、运行库和构建单元构造稳定路径，避免随机暂存目录进入动作键。
func (b executor) logical(p *plan, u *unit, file string) string {
	return filepath.Join(b.opt.Root, ".kaede", "work", "actions", b.opt.Target, b.opt.Profile, p.runtime, stem(u), file)
}

// action 汇集编译、归档和链接共用的缓存参数。调用方再声明具体输入、输出和执行回调。
// 默认按需写出产物，只有需要实际文件的步骤才主动要求落盘。
func (b executor) action(tool, kind, name string, p *plan, u *unit, args []string) actioncache.Action {
	features := u.compileFeatures
	if kind == "link" {
		features = u.linkFeatures
	}
	settings := []actioncache.Setting{{Name: "tool.network", Value: "offline-v1"}}
	if u.platformLinkage != "" {
		settings = append(settings, actioncache.Setting{Name: "platform.linkage", Value: u.platformLinkage})
	}
	if len(u.componentSelection) != 0 {
		settings = append(settings, actioncache.Setting{Name: "dependencies.components", Value: strings.Join(u.componentSelection, ", ")})
	}
	// 预编译组件即使路径相同，内容或选择条件也可能变化，需将依赖身份纳入键。
	providers := u.linkInputs()
	for _, provider := range providers {
		if provider.prebuilt != nil {
			settings = append(settings, actioncache.Setting{Name: actioncache.PrebuiltDependencySetting + provider.pkg + "/" + provider.name, Value: provider.prebuilt.sdk.SHA256})
		}
	}
	return actioncache.Action{
		CacheDir: b.opt.CacheDir, Workspace: b.opt.Root, Directory: u.dir, Package: u.pkg,
		Name: u.key + "/" + name, Kind: kind, ToolID: b.opt.Tools.ID + "/" + b.opt.Target + "/" + p.runtime,
		Target: b.opt.Target, Profile: b.opt.Profile, TargetName: u.name,
		Settings: settings,
		Features: features, DeferOutputs: true, PrepareStage: b.scratch.prepare,
		Args: append([]string{tool}, args...), Environment: b.env, Snapshot: b.snapshot, ImmutableRoots: b.toolchainRoot(),
	}
}

// runAction 只登记成功动作的导出记录和产物。缓存返回的产物按声明的输出顺序一一对应。
func (b executor) runAction(ctx context.Context, action actioncache.Action) (actioncache.Result, error) {
	result, err := b.cache.Run(ctx, action)
	if err == nil {
		if b.export != nil {
			b.export.recordAction(action, b.stage, result.Key)
		}
		for i, artifact := range result.Artifacts {
			if artifact != nil {
				b.outputs.Store(action.Outputs[i], artifact)
			}
		}
	}
	return result, err
}

// artifact 查询输出路径对应的延迟产物。未登记的路径仍由下游当作普通文件读取。
func (b executor) artifact(file string) *actioncache.Artifact {
	value, ok := b.outputs.Load(file)
	if !ok {
		return nil
	}
	return value.(*actioncache.Artifact)
}

// compile 走无模块引用的常规编译路径，返回可供归档或链接的对象文件输入及缓存命中状态。
func (b executor) compile(ctx context.Context, p *plan, u *unit, source, outputDir, tool string, flags []string) (actioncache.Input, bool, error) {
	return b.compileWithModules(ctx, p, u, source, outputDir, tool, flags, moduleReferences{})
}

// compileWithModules 将单个翻译单元及其模块、预编译头和生成文件绑定到编译动作。
// 查缓存和执行工具分别使用逻辑路径与实际路径，依赖扫描还需一组等价的文本包含参数。
func (b executor) compileWithModules(ctx context.Context, p *plan, u *unit, source, outputDir, tool string, flags []string, modules moduleReferences, pchInputs ...*nativePCH) (actioncache.Input, bool, error) {
	name := u.objectName(source)
	output := filepath.Join(outputDir, name)
	logicalOutput := b.logical(p, u, name)
	sourceName := filepath.ToSlash(source)
	// 生成文件的物理位置随构建变化，动作名采用生成器身份及其内部的相对路径。
	generated, synthetic := u.syntheticSources[source]
	if synthetic {
		sourceName = "synthesize/" + generated.file
	}
	declared, declaredGenerated := u.generatedSources[source]
	if declaredGenerated {
		sourceName = "generate/" + declared.generator + "/" + declared.relative
	}
	textual := append(slices.Clone(pchTextualFlags(u, source, flags)), modules.actual...)
	logical := append(slices.Clone(pchTextualFlags(u, source, flags)), modules.logical...)
	physical := textual
	var pch *nativePCH
	if len(pchInputs) != 0 {
		pch = pchInputs[0]
	}
	if pch != nil {
		logical = nativePCHFlags(u, flags, pch.input.LogicalPath)
		physical = nativePCHFlags(u, flags, pch.input.Path)
	}
	a := b.action(tool, "compile", sourceName, p, u, compileArguments(logical, source, logicalOutput, ""))
	if b.opt.Tools.HostGNU() || b.opt.Tools.CL() {
		// 宿主系统的头文件搜索路径和原生 CL 驱动无法通过这里的 Clang 依赖清单校验。
		// 跳过本次复用，下游仍按对象文件的实际内容判断输入是否一致。
		a.UncachedReason = "native compiler inputs are not covered by a verified dependency manifest"
		a.OmitUncachedDepfile = true
	}
	a.Inputs = append([]actioncache.Input{{Path: source, Kind: "source"}}, modules.inputs...)
	if pch != nil {
		a.StagingRoot = b.stage
		a.Inputs = append(a.Inputs, pch.input)
	}
	if declaredGenerated {
		a.Inputs[0].Kind = "generated-source"
	}
	for _, header := range u.generatedHeaders() {
		a.StagingRoot = b.stage
		a.Inputs = append(a.Inputs, actioncache.Input{Path: header, Kind: "generated-header"})
	}
	includes, _ := u.compileInterface()
	a.SearchRoots = unique(append([]string{u.dir}, includes...))
	if u.pch != "" && pchLanguage(source) != "" {
		a.SearchRoots = unique(append(a.SearchRoots, filepath.Dir(u.pch)))
	}
	a.ImmutableRoots = b.compileRoots(u)
	if synthetic {
		a.ImmutableRoots = append(a.ImmutableRoots, generated.root)
		a.Settings = append(a.Settings, generated.settings...)
		a.Inputs[0].Kind = "synthetic-source"
	}
	// 路径映射用等号分隔源和目标，根路径中已有等号时无法可靠地还原映射。
	if strings.ContainsRune(b.opt.Root, '=') || slices.ContainsFunc(a.ImmutableRoots, func(root actioncache.ImmutableRoot) bool {
		return strings.ContainsRune(root.Path, '=')
	}) {
		a.UncachedReason = "a compiler path-prefix root contains an equals sign"
	}
	a.Outputs = []string{output}
	language := sourceLanguage(source)
	preprocessedAssembly := language == "assembler-with-cpp"
	assembly := language == "assembler" || preprocessedAssembly
	if assembly {
		a.Settings = append(a.Settings, actioncache.Setting{Name: "assembly.lexical-audit", Value: "v1"})
		a.OmitUncachedDepfile = true
	}
	// 原始汇编没有预处理阶段，直接检查源字节。带预处理的汇编在扫描时检查展开结果。
	if language == "assembler" && a.UncachedReason == "" {
		digest, reason := rawAssemblyDigest(source)
		if reason != "" {
			a.UncachedReason = assemblyAuditReason + ": " + reason
		}
		a.Inputs[0].ExpectedSHA256 = digest
	}
	if !assembly && pch == nil && len(modules.actual) == 0 {
		a.UndefinedByDriver = b.undefinedMacroProbe(ctx, u.dir, tool, textual)
	}
	if language != "assembler" {
		a.Scan = func(ctx context.Context, dep string) error {
			return b.scanCompileInputs(ctx, u.dir, tool, textual, source, dep, preprocessedAssembly)
		}
	}
	a.Execute = func(ctx context.Context, outputs []string, dep string) error {
		runner := b
		if assembly && zigToolchain(b.opt.Tools) {
			// Zig 自己的缓存键可能漏掉仅由汇编器读取的输入，因而将两级缓存都限制在本次动作内。
			cache := filepath.Join(filepath.Dir(outputs[0]), "zig-assembler-cache")
			runner.env = append(slices.Clone(b.env),
				"ZIG_GLOBAL_CACHE_DIR="+filepath.Join(cache, "global"),
				"ZIG_LOCAL_CACHE_DIR="+filepath.Join(cache, "local"),
			)
		}
		if pch == nil {
			return runner.command(ctx, u.dir, tool, compileArguments(physical, source, outputs[0], dep))
		}
		if err := runner.command(ctx, u.dir, tool, compileArguments(physical, source, outputs[0], "")); err != nil || dep == "" {
			return err
		}
		// 原生预编译头可能记录了生产任务的私有目录。用等价的文本强制包含重新扫描，
		// 获取当前环境的查找路径。使用后还会核验生成预编译头时记录的输入。
		args := append(scanFlags(textual), "-E", "-MD", "-MF", dep, "-MT", "cpx-target", source)
		return runner.commandOutput(ctx, u.dir, tool, args, io.Discard)
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		if u.cABI != nil && ctx.Err() == nil && strings.Contains(err.Error(), "conflicting types") {
			return actioncache.Input{}, false, cABIConflict(u, "implementation disagrees with its C header: %v", err)
		}
		return actioncache.Input{}, false, fmt.Errorf("compile %s (%s): %w", source, u.key, err)
	}
	return actioncache.Input{Path: output, LogicalPath: logicalOutput, Kind: "object", Artifact: b.artifact(output)}, result.Hit, nil
}

// compileArguments 克隆基础参数，再按驱动补上输出选项。
// 仅在请求依赖清单时指定固定的依赖目标名。
func compileArguments(flags []string, source, output, dep string) []string {
	args := slices.Clone(flags)
	if clFlags(flags) {
		return append(args, "/c", "/Fo"+output, source)
	}
	if dep != "" {
		args = append(args, "-MD", "-MF", dep, "-MT", "cpx-target")
	}
	if sourceLanguage(source) == "assembler-with-cpp" {
		// 避免 Windows 反斜杠进入预处理器生成的行标记。
		source = filepath.ToSlash(source)
	}
	return append(args, "-c", "-o", output, source)
}

// archive 将对象文件按计划顺序归档。声明 C ABI 的库在生成和缓存恢复后都要检查归档符号。
func (b executor) archive(ctx context.Context, p *plan, u *unit, objects []actioncache.Input) (bool, error) {
	tool := b.opt.Tools.AR
	args := func(output string, logical bool) []string {
		return archiveArguments(b.opt, output, objects, logical)
	}
	a := b.action(tool, "archive", u.name, p, u, args(b.logical(p, u, filepath.Base(u.output)), true))
	a.Inputs = objects
	a.Outputs = []string{u.output}
	var witness string
	if u.cABI != nil {
		witness = b.bindCABIAction(&a, u)
		// 复用时也要在私有暂存区读取归档，必须在返回给下游前将文件写出。
		a.DeferOutputs = false
	}
	a.Execute = func(ctx context.Context, outputs []string, depfile string) error {
		if witness != "" {
			if err := b.checkCABIHeader(ctx, u, witness, depfile); err != nil {
				return err
			}
		}
		if err := b.command(ctx, u.dir, tool, args(outputs[0], false)); err != nil {
			return err
		}
		if witness != "" {
			return checkCABIArchive(b.opt.Target, u, outputs[0])
		}
		return nil
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return false, fmt.Errorf("archive %s: %w", u.key, err)
	}
	if witness != "" && result.Hit {
		if err := checkCABIArchive(b.opt.Target, u, u.output); err != nil {
			return false, fmt.Errorf("archive %s: %w", u.key, err)
		}
	}
	return result.Hit, nil
}

// archiveArguments 在动作键与真实命令之间切换输入路径，并对兼容的归档器启用确定性模式 D。
func archiveArguments(opt Options, output string, objects []actioncache.Input, logical bool) []string {
	if opt.Tools.CL() {
		return addInputs([]string{"/nologo", "/out:" + output}, objects, logical)
	}
	return addInputs(append(slices.Clone(opt.Tools.ARArgs), "rcsD", output), objects, logical)
}

// linkInput 在文件身份之外保留依赖来源和整库链接要求，以便构造不同平台的链接参数。
type linkInput struct {
	actioncache.Input
	dependency   *unit
	wholeArchive bool
}

// plannedLinkInputs 先放本目标的对象文件，再按依赖顺序选择库。共享库自行承担其系统库依赖，
// 有导入库时链接导入库，跨 C ABI 边界时不附加计划的运行库。
func plannedLinkInputs(p *plan, u *unit, objects []actioncache.Input) ([]linkInput, []string) {
	inputs := make([]linkInput, 0, len(objects))
	for _, object := range objects {
		inputs = append(inputs, linkInput{Input: object})
	}
	system := slices.Clone(u.systemLibraries)
	for _, dep := range u.linkDependencies() {
		lib := dep.unit
		if lib.kind != "sharedlib" {
			system = append(system, lib.systemLibraries...)
		}
		file := lib.output
		if lib.importLibrary != "" {
			file = lib.importLibrary
		}
		if file != "" {
			inputs = append(inputs, linkInput{Input: actioncache.Input{Path: file, Kind: lib.kind},
				dependency: lib, wholeArchive: dep.wholeArchive})
		}
	}
	if p.runtimeLibrary != "" && !u.cABIBoundary() {
		inputs = append(inputs, linkInput{Input: actioncache.Input{Path: p.runtimeLibrary, Kind: "runtime"}})
	}
	return inputs, system
}

// linkArguments 保持输入次序和整库链接的作用范围。
// 相同的组装过程同时服务于动作键和工具执行。
func linkArguments(opt Options, p *plan, u *unit, output, implib, linker, script string, inputs []linkInput, libraries []string, canonical bool) (string, []string) {
	if opt.Target == model.MSVCTarget {
		return msvcLinkArguments(opt, p, u, output, implib, inputs, libraries, canonical)
	}
	tool, flags := linkFlags(opt, p, u, output, implib)
	if linker != "" {
		flags = append(flags, "--ld-path="+linker)
	}
	if script != "" {
		flags = append(flags, "-T", script)
	}
	args := append(flags, "-o", output)
	for _, input := range inputs {
		file := input.Path
		if canonical && input.LogicalPath != "" {
			file = input.LogicalPath
		}
		if input.wholeArchive {
			args = appendWholeArchive(args, file)
		} else {
			args = append(args, file)
		}
	}
	args = append(args, libraries...)
	if opt.Tools.Flavor == "clang-linux" {
		args = append(args, opt.Tools.LinuxLinkInputs(u.kind == "sharedlib", p.useCXX && !u.cABIBoundary() && p.runtimeLibrary == "")...)
	}
	return tool, args
}

// link 将依赖产物、系统库和链接脚本绑定为一个链接动作，成功后保留供导出使用的动作键。
func (b executor) link(ctx context.Context, p *plan, u *unit, objects []actioncache.Input) (bool, error) {
	inputs, system := plannedLinkInputs(p, u, objects)
	// 预编译库从 SDK 取得稳定路径，项目内构建的库还可按产物句柄延迟写出。
	for i := range inputs {
		if input := &inputs[i]; input.dependency != nil {
			if sdk := input.dependency.prebuilt; sdk != nil {
				input.LogicalPath = sdk.logicalPath(input.Path)
			} else {
				input.LogicalPath = b.logical(p, input.dependency, filepath.Base(input.Path))
				input.Artifact = b.artifact(input.Path)
			}
		}
	}
	libraries, libraryFiles, err := systemLibraries(b.opt.Tools, system)
	if err != nil {
		return false, fmt.Errorf("link %s: %w", u.key, err)
	}
	main := b.logical(p, u, filepath.Base(u.output))
	var importLib string
	if u.importLibrary != "" {
		importLib = b.logical(p, u, filepath.Base(u.importLibrary))
	}
	linker, _ := b.opt.Tools.VerifiedFile("bin/ld.lld.exe")
	var script string
	if reproducibleELF(b.opt) {
		// 脚本在执行时才写入临时目录。键中使用内容摘要，确保脚本有变化时重新链接。
		script = "cpx-" + digest(reproducibleELFScript) + ".ld"
	}
	tool, canonical := linkArguments(b.opt, p, u, main, importLib, linker, script, inputs, libraries, true)
	a := b.action(tool, "link", u.name, p, u, canonical)
	if b.opt.Tools.HostGNU() {
		a.UncachedReason = "local linker uses mutable host libraries"
	}
	for _, input := range inputs {
		a.Inputs = append(a.Inputs, input.Input)
	}
	for _, file := range libraryFiles {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: file, Kind: "system-library"})
	}
	a.Outputs = []string{u.output}
	if u.importLibrary != "" {
		a.Outputs = append(a.Outputs, u.importLibrary)
	}
	var witness string
	if u.cABI != nil {
		witness = b.bindCABIAction(&a, u)
	}
	a.Execute = func(ctx context.Context, outputs []string, depfile string) error {
		if witness != "" {
			if err := b.checkCABIHeader(ctx, u, witness, depfile); err != nil {
				return err
			}
		}
		var importLib string
		if len(outputs) > 1 {
			importLib = outputs[1]
		}
		var scriptPath string
		if script != "" {
			scriptPath = filepath.Join(filepath.Dir(outputs[0]), "cpx-keep-project-debug.ld")
			if err := os.WriteFile(scriptPath, []byte(reproducibleELFScript), 0o600); err != nil {
				return err
			}
		}
		_, args := linkArguments(b.opt, p, u, outputs[0], importLib, linker, scriptPath, inputs, libraries, false)
		if err := b.command(ctx, u.dir, tool, args); err != nil {
			return err
		}
		if u.cABI != nil {
			return checkCABIBinary(b.opt.Target, u, objects, outputs[0])
		}
		return nil
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return false, fmt.Errorf("link %s: %w", u.key, err)
	}
	u.linkKey = result.Key
	return result.Hit, nil
}

// addInputs 依次追加输入路径，只有构造规范参数且输入声明了逻辑路径时才替换真实路径。
func addInputs(args []string, inputs []actioncache.Input, canonical bool) []string {
	for _, input := range inputs {
		path := input.Path
		if canonical && input.LogicalPath != "" {
			path = input.LogicalPath
		}
		args = append(args, path)
	}
	return args
}

// command 运行无需单独消费标准输出的工具，失败时将输出并入诊断。
func (b executor) command(ctx context.Context, dir, tool string, args []string) error {
	return b.commandOutput(ctx, dir, tool, args, nil)
}

// commandOutput 优先交给平台沙箱处理。直接运行时准备进程路径和响应文件，
// 即使命令失败也要清理临时文件，并保留路径释放时的错误。
func (b executor) commandOutput(ctx context.Context, dir, tool string, args []string, stdout io.Writer) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	var output bytes.Buffer
	if stdout == nil {
		stdout = &output
	}
	if handled, err := b.sandboxCommand(ctx, dir, tool, args, stdout, &output); handled {
		return toolCommandError(tool, output.String(), err)
	}
	cmd := exec.CommandContext(ctx, tool)
	cmd.Dir = dir
	cmd.Env = b.env
	toolRoot := ""
	if root := b.opt.Tools.Root; root != "" {
		if rel, err := filepath.Rel(root, tool); err == nil && filepath.IsLocal(rel) {
			toolRoot = root
		}
	}
	release, err := platform.PrepareProcessPaths(cmd, toolRoot)
	if err != nil {
		return err
	}
	if release != nil {
		defer func() { resultErr = errors.Join(resultErr, release()) }()
	}
	if cmd.Path != tool && toolRoot != "" {
		// 只调整转交给 Clang 的已校验链接器路径。源文件和库保持缓存所用的路径拼写。
		if linker, ok := b.opt.Tools.VerifiedFile("bin/ld.lld.exe"); ok && filepath.Dir(tool) == filepath.Dir(linker) {
			if at := slices.Index(args, "--ld-path="+linker); at >= 0 {
				args = slices.Clone(args)
				args[at] = "--ld-path=" + filepath.Join(filepath.Dir(cmd.Path), filepath.Base(linker))
			}
		}
	}
	args, responses, err := b.responseArguments(cmd.Path, args)
	defer func() {
		for _, response := range responses {
			_ = os.Remove(response)
		}
	}()
	if err != nil {
		return err
	}
	cmd.Args = append(cmd.Args, args...)
	cmd.Stderr = &output
	cmd.Stdout = stdout
	err = platform.RunToolCommand(ctx, cmd)
	return toolCommandError(tool, output.String(), err)
}

// toolCommandError 为失败附加工具名和非空诊断，保留原始错误供上层判断取消或退出状态。
func toolCommandError(tool, output string, err error) error {
	if err == nil {
		return nil
	}
	if message := strings.TrimSpace(output); message != "" {
		return fmt.Errorf("%s: %w\n%s", filepath.Base(tool), err, message)
	}
	return fmt.Errorf("%s: %w", filepath.Base(tool), err)
}
