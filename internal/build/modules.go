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

	"cpx/internal/actioncache"
	"cpx/internal/platform"
)

type builtModule struct {
	provider     *moduleUnit
	input        actioncache.Input
	task         *nativeTask
	verifyInputs func() error
	sourceSHA256 string
	sdkSource    string
	sdkSHA256    string
}

type moduleReferences struct {
	inputs          []actioncache.Input
	actual, logical []string
}

func (p *plan) moduleSource(u *unit, source string) *moduleUnit {
	if p.modules == nil {
		return nil
	}
	return p.modules.sources[moduleSource{u, source}]
}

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

func moduleBuildCandidate(plans []*plan) bool {
	return slices.ContainsFunc(plans, modulePlanCandidate)
}

// prepareModules resolves providers before the compile DAG is created. A BMI
// task only becomes runnable after the BMIs it directly imports are ready.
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
		work := filepath.Join(b.opt.Root, ".cpx", "work")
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

func publicModule(module *moduleUnit) bool {
	return module.exported && !strings.Contains(module.provides, ":")
}

func bmiArguments(flags []string, source, output, dep string) []string {
	args := slices.Clone(flags)
	if dep != "" {
		args = append(args, "-MD", "-MF", dep, "-MT", "cpx-module")
	}
	return append(args, "-x", "c++-module", "--precompile", "-o", output, source)
}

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
		// The Windows sandbox removes each command's private input tree.
		// Embed the frontend's file contents for later PCM readers.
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

func (b executor) executeModuleBMI(ctx context.Context, dir, tool string, flags []string, source, output, dep string) error {
	if zigToolchain(b.opt.Tools) {
		return b.zigModuleCC1(ctx, dir, tool, source, output, dep, flags, "")
	}
	return b.command(ctx, dir, tool, bmiArguments(flags, source, output, dep))
}

// Retained BMIs give IDE commands and dependent BMIs a stable physical path
// after the current process's native staging directory is removed.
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
	dir := filepath.Join(b.opt.Root, ".cpx", "work", "bmi", b.opt.Target, digest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file := filepath.Join(dir, leaf)
	release, err := platform.LeaseFile(ctx, file+".lock", platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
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

// The Zig wrapper does not implement the module driver's language selection.
// Ask the bundled driver to resolve the effective target, resource roots and
// ABI options, then run that same bundled executable's Clang frontend.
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
