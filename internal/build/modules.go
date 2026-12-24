package build

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/platform"
)

// builtModule 关联模块声明、构建任务和二进制模块接口（BMI）。
// 分别记录构建前的源码摘要与导出用预处理接口摘要，供发布前复核。
type builtModule struct {
	provider     *moduleUnit
	input        actioncache.Input
	task         *nativeTask
	verifyInputs func() error
	sourceSHA256 string
	sdkSource    string
	sdkSHA256    string
}

// moduleReferences 将导入的 BMI 同时表示为缓存输入、实际编译参数及用于计算动作键的逻辑参数。
type moduleReferences struct {
	inputs          []actioncache.Input
	actual, logical []string
}

// moduleSource 用构建单元与文件路径共同查找扫描记录，
// 同一份源码在不同目标下可能有不同的模块依赖。
func (p *plan) moduleSource(u *unit, source string) *moduleUnit {
	if p.modules == nil {
		return nil
	}
	return p.modules.sources[moduleSource{u, source}]
}

// moduleReferences 递归收集直接和间接导入的模块。按依赖优先的顺序去重，
// 保证两组参数与输入逐项对应。
func (p *plan) moduleReferences(record *moduleUnit) moduleReferences {
	var refs moduleReferences
	if record == nil {
		return refs
	}
	seen := make(map[string]bool)
	var add func(string)
	add = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		product := p.moduleProducts[name]
		for _, required := range product.provider.requires {
			add(required)
		}
		refs.inputs = append(refs.inputs, product.input)
		prefix := "-fmodule-file=" + name + "="
		refs.actual = append(refs.actual, prefix+product.input.Path)
		refs.logical = append(refs.logical, prefix+product.input.LogicalPath)
	}
	for _, name := range record.requires {
		add(name)
	}
	return refs
}

// moduleBuildCandidate 只要有一个计划可能使用模块，就需要在常规编译之前安排模块准备阶段。
func moduleBuildCandidate(plans []*plan) bool {
	return slices.ContainsFunc(plans, modulePlanCandidate)
}

// prepareModules 先准备配置头并解析模块提供者，再为各接口建立 BMI 任务。
// 每个任务只显式等待直接导入的 BMI，传递依赖由任务图保证。
// 返回值汇总执行过的任务是否全部命中。
func (b executor) prepareModules(ctx context.Context, plans []*plan) (bool, error) {
	if err := b.scratch.prepare(); err != nil {
		return false, err
	}
	configure, _ := b.configureTasks(plans)
	allHits := true
	observe := func(event Event) {
		allHits = allHits && event.Hit
		if b.opt.Progress != nil {
			b.opt.Progress(event)
		}
	}
	if b.opt.SyncOnly {
		work := filepath.Join(b.opt.Root, ".kaede", "work")
		if err := syncGeneratedHeaders(ctx, b.opt, work, plans, make(map[string]string)); err != nil {
			return false, err
		}
	} else if err := runNativeTasks(ctx, configure, b.opt.Jobs, observe); err != nil {
		return false, err
	}
	var tasks []*nativeTask
	for i, p := range plans {
		if !modulePlanCandidate(p) {
			continue
		}
		graph, err := b.scanModules(ctx, p)
		if err != nil {
			return false, err
		}
		p.modules = graph
		if err := p.checkSDKModuleIdentity(); err != nil {
			return false, err
		}
		p.moduleProducts = make(map[string]*builtModule, len(graph.providers))
		var exportProviders map[string]bool
		if b.opt.Export {
			exportProviders, err = sdkModuleProviders(p)
			if err != nil {
				return false, err
			}
		}
		// 扫描结果已按依赖优先排序，所以创建当前任务时可以直接引用先前登记的提供者。
		for _, provider := range graph.order {
			if provider.provides == "" {
				continue
			}
			product := &builtModule{provider: provider}
			task := &nativeTask{kind: "module-bmi", name: provider.provides}
			task.run = func(ctx context.Context) (bool, error) {
				sourceSHA256, _, err := readProduct(provider.source.path)
				if err != nil {
					return false, err
				}
				product.sourceSHA256 = sourceSHA256
				hit, err := b.compileBMI(ctx, p, product, i, exportProviders[provider.provides])
				return hit, err
			}
			product.task = task
			for _, name := range provider.requires {
				task.after(p.moduleProducts[name].task)
			}
			p.moduleProducts[provider.provides] = product
			tasks = append(tasks, task)
		}
	}
	if err := runNativeTasks(ctx, tasks, b.opt.Jobs, observe); err != nil {
		return false, err
	}
	return allHits, nil
}

// verifyModuleInputs 在发布前再次检查模块源码和动作记录的输入，
// 防止构建期间的修改混入同一批产物。
func verifyModuleInputs(plans []*plan) error {
	for _, p := range plans {
		if p.modules == nil {
			continue
		}
		for _, provider := range p.modules.order {
			module := p.moduleProducts[provider.provides]
			if module == nil {
				continue
			}
			source := provider.source.path
			actual, _, err := readProduct(source)
			if err != nil {
				return err
			}
			if actual != module.sourceSHA256 {
				return fmt.Errorf("WORKSPACE_CHANGED: module interface %s changed during the build", source)
			}
			if module.verifyInputs != nil {
				if err := module.verifyInputs(); err != nil {
					return fmt.Errorf("WORKSPACE_CHANGED: module %s: %w", provider.provides, err)
				}
			}
		}
	}
	return nil
}

// checkSDKModuleIdentity 将实际扫描到的模块名和公开性与预编译 SDK 声明逐项比对，
// 拒绝接口与清单不符的包。
func (p *plan) checkSDKModuleIdentity() error {
	for _, unit := range p.units {
		if unit.prebuilt == nil {
			continue
		}
		for _, module := range unit.prebuilt.component.Modules {
			source := unit.prebuilt.file(module.Source)
			info := p.moduleSource(unit, source)
			if info == nil || info.provides != module.Name || module.Public != publicModule(info) {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK module source %q differs from its declared module %q", module.Source, module.Name)
			}
		}
	}
	return nil
}

// publicModule 只把导出的主接口视为对外入口，分区随引用它的模块一同处理。
func publicModule(module *moduleUnit) bool {
	return module.exported && !strings.Contains(module.provides, ":")
}

// bmiArguments 为 Clang 组装模块预编译命令，可同时指定用于跟踪头文件的依赖文件。
func bmiArguments(flags []string, source, output, dep string) []string {
	args := slices.Clone(flags)
	if dep != "" {
		args = append(args, "-MD", "-MF", dep, "-MT", "cpx-module")
	}
	return append(args, "-x", "c++-module", "--precompile", "-o", output, source)
}

// compileBMI 编译单个模块接口，绑定源码摘要、导入的 BMI 和可见头文件。
// 需要导出时还将可供 SDK 使用的预处理接口登记为同一动作的第二份输出。
func (b executor) compileBMI(ctx context.Context, p *plan, product *builtModule, index int, exportSDK bool) (bool, error) {
	provider := product.provider
	u, source := provider.source.unit, provider.source.path
	name := provider.provides
	leaf := digest(name)[:20] + ".pcm"
	output := filepath.Join(b.stage, "m", fmt.Sprint(index), leaf)
	logicalPath := path.Join(actioncache.StagingPath, "modules", leaf)
	tool, flags := b.nativeCompileFlags(p, u, source)
	flags = pchTextualFlags(u, source, flags)
	if runtime.GOOS == "windows" {
		// Windows 沙箱会在每条命令结束后清除私有输入树，将文件内容嵌入 PCM 供后续前端读取。
		flags = append(flags, "-Xclang", "-fmodules-embed-all-files")
	}
	sdkModule, fromSDK := u.sdkModule(source)
	if sdkModule.Preprocessed {
		flags = sdkModuleFlags(flags)
	}
	refs := p.moduleReferences(provider)
	a := b.action(tool, "module-bmi", name, p, u,
		bmiArguments(append(slices.Clone(flags), refs.logical...), source, logicalPath, ""))
	a.StagingRoot = b.stage
	a.Settings = append(a.Settings, actioncache.Setting{Name: "module.name", Value: name})
	a.Outputs = []string{output}
	a.Inputs = append([]actioncache.Input{{Path: source, Kind: "module-interface", ExpectedSHA256: product.sourceSHA256}}, refs.inputs...)
	// 来自 SDK 的接口受发布清单约束，必须使用清单摘要校验，不能只接受本次读取的值。
	if fromSDK {
		a.Inputs[0].ExpectedSHA256 = sdkModule.SHA256
	}
	for _, header := range u.generatedHeaders() {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: header, Kind: "generated-header"})
	}
	includes, _ := u.compileInterface()
	a.SearchRoots = unique(append([]string{u.dir}, includes...))
	a.ImmutableRoots = b.compileRoots(u)
	actual := append(slices.Clone(flags), refs.actual...)
	var sdkOutput string
	if exportSDK && !fromSDK {
		sdkOutput = strings.TrimSuffix(output, ".pcm") + ".cppm"
		a.Outputs = append(a.Outputs, sdkOutput)
		a.Settings = append(a.Settings, actioncache.Setting{Name: "module.sdk", Value: "preprocessed-v1"})
		// 导出的接口必须能追溯到已验证的输入，无法跟踪时不能退回普通的无缓存构建。
		a.RequireTracked = true
	}
	a.Scan = func(ctx context.Context, dep string) error {
		args := modulePreprocessArgs(b.opt, actual, source)
		args = append(args[:len(args)-1], "-MD", "-MF", dep, "-MT", "cpx-module", source)
		var audit datePragmaAudit
		if err := b.commandOutput(ctx, u.dir, tool, args, &audit); err != nil {
			if strings.Contains(err.Error(), "[-Werror,-Wdate-time]") {
				return actioncache.ErrTimeMacro
			}
			return err
		}
		audit.finishLine()
		if audit.suppressed {
			return actioncache.ErrTimeMacro
		}
		return nil
	}
	a.Execute = func(ctx context.Context, out []string, dep string) error {
		if err := b.executeModuleBMI(ctx, u.dir, tool, actual, source, out[0], dep); err != nil {
			return err
		}
		if sdkOutput != "" {
			if err := b.captureSDKModule(ctx, provider, tool, flags, refs.actual, out[1]); err != nil {
				return fmt.Errorf("MODULE_SDK_UNAVAILABLE: %s: %w", name, err)
			}
		}
		return nil
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return false, fmt.Errorf("compile BMI %s (%s): %w", name, u.key, err)
	}
	input := actioncache.Input{Path: output, LogicalPath: logicalPath, Kind: "module-bmi", Artifact: b.artifact(output)}
	if err := b.retainBMI(ctx, &input, leaf); err != nil {
		return false, err
	}
	if sdkOutput != "" {
		artifact := b.artifact(sdkOutput)
		if artifact == nil {
			return false, fmt.Errorf("MODULE_SDK_UNAVAILABLE: missing verified preprocessed interface for %s", name)
		}
		if err := artifact.Materialize(ctx, sdkOutput); err != nil {
			return false, err
		}
		product.sdkSource, product.sdkSHA256 = sdkOutput, strings.TrimPrefix(artifact.Digest(), "sha256:")
	}
	product.input = input
	product.verifyInputs = result.Verify
	return result.Hit, nil
}

// executeModuleBMI 按驱动能力选择执行方式。Zig 需要调用它自带的 Clang 前端，
// 其他工具直接预编译。
func (b executor) executeModuleBMI(ctx context.Context, dir, tool string, flags []string, source, output, dep string) error {
	if zigToolchain(b.opt.Tools) {
		return b.zigModuleCC1(ctx, dir, tool, source, output, dep, flags, "")
	}
	return b.command(ctx, dir, tool, bmiArguments(flags, source, output, dep))
}

// retainBMI 按内容摘要保留 BMI，使 IDE 和下游模块在本次暂存目录清理后仍有稳定的物理路径。
func (b executor) retainBMI(ctx context.Context, input *actioncache.Input, leaf string) error {
	var digest string
	if input.Artifact != nil {
		digest = strings.TrimPrefix(input.Artifact.Digest(), "sha256:")
	} else {
		var err error
		digest, _, err = readProduct(input.Path)
		if err != nil {
			return err
		}
	}
	dir := filepath.Join(b.opt.Root, ".kaede", "work", "bmi", b.opt.Target, digest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file := filepath.Join(dir, leaf)
	release, err := platform.LeaseFile(ctx, file+".lock", platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
	// 锁内核对已有文件，只有缺失或摘要不符时才从缓存或当前动作输出重新写入。
	if got, _, err := readProduct(file); err != nil || got != digest {
		if input.Artifact != nil {
			if err := input.Artifact.Materialize(ctx, file); err != nil {
				return err
			}
		} else if err := copyBuildProduct(input.Path, file, exportMetadataMode()); err != nil {
			return err
		}
	}
	input.Path = file
	return nil
}

// compileModuleObject 将已验证的 PCM 编译成可链接的对象文件，
// 当前模块和传递导入的 BMI 共同决定缓存键。
func (b executor) compileModuleObject(ctx context.Context, p *plan, u *unit, source, outputDir, tool string, flags []string, provider *moduleUnit) (actioncache.Input, bool, error) {
	name := u.objectName(source)
	output, logical := filepath.Join(outputDir, name), b.logical(p, u, name)
	bmi := p.moduleProducts[provider.provides].input
	refs := p.moduleReferences(provider)
	args := func(deps []string, input, output string) []string {
		command := append(slices.Clone(flags), deps...)
		return append(command, "-Wno-unused-command-line-argument", "-x", "pcm", "-c", "-o", output, input)
	}
	a := b.action(tool, "module-object", provider.provides, p, u, args(refs.logical, bmi.LogicalPath, logical))
	a.Inputs = append([]actioncache.Input{bmi}, refs.inputs...)
	a.Outputs = []string{output}
	a.Settings = append(a.Settings, actioncache.Setting{Name: "module.name", Value: provider.provides})
	a.StagingRoot = b.stage
	a.ImmutableRoots = b.compileRoots(u)
	a.Execute = func(ctx context.Context, outputs []string, _ string) error {
		if zigToolchain(b.opt.Tools) {
			return b.zigModuleCC1(ctx, u.dir, tool, source, outputs[0], "", append(slices.Clone(flags), refs.actual...), bmi.Path)
		}
		return b.command(ctx, u.dir, tool, args(refs.actual, bmi.Path, outputs[0]))
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return actioncache.Input{}, false, fmt.Errorf("compile module object %s (%s): %w", provider.provides, u.key, err)
	}
	return actioncache.Input{Path: output, LogicalPath: logical, Kind: "object", Artifact: b.artifact(output)}, result.Hit, nil
}

// zigModuleCC1 Zig 包装器无法直接选择模块语言。
// 先用 -### 取得实际目标、资源目录和 ABI 参数，
// 再用同一可执行文件运行 Clang 前端，按是否提供 PCM 选择生成接口或对象文件。
func (b executor) zigModuleCC1(ctx context.Context, dir, tool, source, output, dep string, flags []string, pcm string) error {
	args := append(slices.Clone(flags), "-###", "-x", "c++")
	args = compileArguments(args, source, output, dep)
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Dir, cmd.Env = dir, b.env
	var trace strings.Builder
	cmd.Stdout, cmd.Stderr = &trace, &trace
	if err := platform.RunToolCommand(ctx, cmd); err != nil {
		return toolCommandError(tool, trace.String(), err)
	}
	frontend, err := zigModuleFrontend(trace.String(), tool, source)
	if err != nil {
		return err
	}
	if pcm == "" {
		frontend[slices.Index(frontend, "-emit-obj")] = "-emit-module-interface"
	} else {
		frontend[len(frontend)-2] = "pcm"
		frontend[len(frontend)-1] = pcm
	}
	return b.command(ctx, dir, tool, frontend)
}

// zigModuleFrontend 逐个解码驱动输出的带引号参数。
// 仅接收工具路径、前端模式、输出操作和末尾源码参数都匹配的命令。
func zigModuleFrontend(trace, tool, source string) ([]string, error) {
	for _, line := range strings.Split(trace, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, `"`) {
			continue
		}
		var args []string
		for line != "" {
			quoted, err := strconv.QuotedPrefix(line)
			if err != nil {
				return nil, fmt.Errorf("invalid bundled Zig frontend arguments: %w", err)
			}
			value, err := strconv.Unquote(quoted)
			if err != nil {
				return nil, err
			}
			args = append(args, value)
			line = strings.TrimSpace(line[len(quoted):])
		}
		if len(args) > 5 && filepath.Clean(args[0]) == filepath.Clean(tool) && args[1] == "-cc1" &&
			slices.Contains(args, "-emit-obj") && slices.Equal(args[len(args)-3:], []string{"-x", "c++", source}) {
			return args[1:], nil
		}
	}
	return nil, fmt.Errorf("bundled Zig did not report the expected Clang frontend invocation for %s", source)
}
