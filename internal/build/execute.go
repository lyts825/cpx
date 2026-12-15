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

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/platform"
)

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

func (b executor) logical(p *plan, u *unit, file string) string {
	return filepath.Join(b.opt.Root, ".cpx", "work", "actions", b.opt.Target, b.opt.Profile, p.runtime, stem(u), file)
}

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

func (b executor) artifact(file string) *actioncache.Artifact {
	value, ok := b.outputs.Load(file)
	if !ok {
		return nil
	}
	return value.(*actioncache.Artifact)
}

func (b executor) compile(ctx context.Context, p *plan, u *unit, source, outputDir, tool string, flags []string) (actioncache.Input, bool, error) {
	return b.compileWithModules(ctx, p, u, source, outputDir, tool, flags, moduleReferences{})
}

func (b executor) compileWithModules(ctx context.Context, p *plan, u *unit, source, outputDir, tool string, flags []string, modules moduleReferences, pchInputs ...*nativePCH) (actioncache.Input, bool, error) {
	name := u.objectName(source)
	output := filepath.Join(outputDir, name)
	logicalOutput := b.logical(p, u, name)
	sourceName := filepath.ToSlash(source)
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
		// System include paths and the native CL driver cannot certify a
		// Clang depfile. Preserve object content tracking for downstream jobs.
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
			// Zig also caches assembled objects internally. Their cache keys
			// miss assembler-only inputs, so use this action's temporary cache.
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
		// A native PCH's recorded file names can refer to the producer's
		// private sandbox. Discover the current source and header lookup
		// paths through Clang's equivalent textual forced include.
		// The PCH producer's certified inputs are also checked after use.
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

func compileArguments(flags []string, source, output, dep string) []string {
	args := slices.Clone(flags)
	if clFlags(flags) {
		return append(args, "/c", "/Fo"+output, source)
	}
	if dep != "" {
		args = append(args, "-MD", "-MF", dep, "-MT", "cpx-target")
	}
	if sourceLanguage(source) == "assembler-with-cpp" {
		// Keep Windows backslashes out of the preprocessor's line markers.
		source = filepath.ToSlash(source)
	}
	return append(args, "-c", "-o", output, source)
}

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
		// Inspect the restored archive in the private stage before it is used.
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

func archiveArguments(opt Options, output string, objects []actioncache.Input, logical bool) []string {
	if opt.Tools.CL() {
		return addInputs([]string{"/nologo", "/out:" + output}, objects, logical)
	}
	return addInputs(append(slices.Clone(opt.Tools.ARArgs), "rcsD", output), objects, logical)
}

type linkInput struct {
	actioncache.Input
	dependency   *unit
	wholeArchive bool
}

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

func (b executor) link(ctx context.Context, p *plan, u *unit, objects []actioncache.Input) (bool, error) {
	inputs, system := plannedLinkInputs(p, u, objects)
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
		// Include the embedded script's content identity in the action key.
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

func (b executor) command(ctx context.Context, dir, tool string, args []string) error {
	return b.commandOutput(ctx, dir, tool, args, nil)
}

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
		// Move only the verified executable handed off to Clang. Source
		// and library paths retain the stable spellings used by the cache.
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

func toolCommandError(tool, output string, err error) error {
	if err == nil {
		return nil
	}
	if message := strings.TrimSpace(output); message != "" {
		return fmt.Errorf("%s: %w\n%s", filepath.Base(tool), err, message)
	}
	return fmt.Errorf("%s: %w", filepath.Base(tool), err)
}
