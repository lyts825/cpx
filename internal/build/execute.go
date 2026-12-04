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
	"cpx/internal/platform"
)

type executor struct {
	opt      Options
	stage    string
	env      []string
	snapshot *actioncache.SearchSnapshot
	scratch  *nativeStage
	cache    *actioncache.Session
	outputs  *sync.Map
}

func (b executor) logical(p *plan, u *unit, file string) string {
	return filepath.Join(b.opt.Root, ".cpx", "work", "actions", b.opt.Target, b.opt.Profile, p.runtime, stem(u), file)
}

func (b executor) action(tool, kind, name string, p *plan, u *unit, args []string) actioncache.Action {
	features := u.compileFeatures
	if kind == "link" {
		features = u.linkFeatures
	}
	return actioncache.Action{
		CacheDir: b.opt.CacheDir, Workspace: b.opt.Root, Directory: u.dir, Package: u.pkg,
		Name: u.key + "/" + name, Kind: kind, ToolID: b.opt.Tools.ID + "/" + b.opt.Target + "/" + p.runtime,
		Features: features, DeferOutputs: true, PrepareStage: b.scratch.prepare,
		Args: append([]string{tool}, args...), Environment: b.env, Snapshot: b.snapshot, ImmutableRoots: b.toolchainRoot(),
	}
}

func (b executor) runAction(ctx context.Context, action actioncache.Action) (actioncache.Result, error) {
	result, err := b.cache.Run(ctx, action)
	if err == nil {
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
	name := u.objectName(source)
	output := filepath.Join(outputDir, name)
	logicalOutput := b.logical(p, u, name)
	a := b.action(tool, "compile", filepath.ToSlash(source), p, u, compileArguments(flags, source, logicalOutput, ""))
	a.Inputs = []actioncache.Input{{Path: source, Kind: "source"}}
	for _, header := range u.generatedHeaders() {
		a.StagingRoot = b.stage
		a.Inputs = append(a.Inputs, actioncache.Input{Path: header, Kind: "generated-header"})
	}
	includes, _ := u.compileInterface()
	a.SearchRoots = unique(append([]string{u.dir}, includes...))
	a.ImmutableRoots = b.compileRoots(u)
	if strings.ContainsRune(b.opt.Root, '=') || slices.ContainsFunc(a.ImmutableRoots, func(root actioncache.ImmutableRoot) bool {
		return strings.ContainsRune(root.Path, '=')
	}) {
		a.UncachedReason = "a compiler path-prefix root contains an equals sign"
	}
	a.Outputs = []string{output}
	language := sourceLanguage(source)
	assembly := language == "assembler" || language == "assembler-with-cpp"
	if assembly {
		// The assembler can read .include and .incbin files after preprocessing.
		a.UncachedReason = "assembler dependencies are not covered by the C dependency file"
	} else {
		a.Scan = func(ctx context.Context, dep string) error {
			// -M suppresses warnings, including active date and time expansions.
			args := append(slices.Clone(flags), "-E", "-MD", "-MF", dep, "-MT", "cpx-target", "-Wsystem-headers", "-Werror=date-time", source)
			var audit datePragmaAudit
			if err := b.commandOutput(ctx, u.dir, tool, args, &audit); err != nil {
				if strings.Contains(err.Error(), "[-Werror,-Wdate-time]") {
					return actioncache.ErrTimeMacro
				}
				return err
			}
			audit.finishLine()
			if audit.suppressed {
				return fmt.Errorf("%w: compiler input disables the diagnostic", actioncache.ErrTimeMacro)
			}
			return nil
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
		return runner.command(ctx, u.dir, tool, compileArguments(flags, source, outputs[0], dep))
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
	if dep != "" {
		args = append(args, "-MD", "-MF", dep, "-MT", "cpx-target")
	}
	return append(args, "-c", "-o", output, source)
}

func (b executor) archive(ctx context.Context, p *plan, u *unit, objects []actioncache.Input) (bool, error) {
	tool := b.opt.Tools.AR
	args := func(output string, logical bool) []string {
		return addInputs(append(slices.Clone(b.opt.Tools.ARArgs), "rcsD", output), objects, logical)
	}
	a := b.action(tool, "archive", u.name, p, u, args(b.logical(p, u, filepath.Base(u.output)), true))
	a.Inputs = objects
	a.Outputs = []string{u.output}
	a.Execute = func(ctx context.Context, outputs []string, _ string) error {
		return b.command(ctx, u.dir, tool, args(outputs[0], false))
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return false, fmt.Errorf("archive %s: %w", u.key, err)
	}
	return result.Hit, nil
}

func (b executor) link(ctx context.Context, p *plan, u *unit, objects []actioncache.Input) (bool, error) {
	inputs := slices.Clone(objects)
	system := slices.Clone(u.systemLibraries)
	for _, lib := range u.linkInputs() {
		if lib.kind != "sharedlib" {
			system = append(system, lib.systemLibraries...)
		}
		file := lib.output
		if lib.importLibrary != "" {
			file = lib.importLibrary
		}
		if file != "" {
			inputs = append(inputs, actioncache.Input{Path: file, LogicalPath: b.logical(p, lib, filepath.Base(file)), Kind: lib.kind, Artifact: b.artifact(file)})
		}
	}
	if p.runtimeLibrary != "" && u.cABI == nil {
		inputs = append(inputs, actioncache.Input{Path: p.runtimeLibrary, Kind: "runtime"})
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
	tool, canonical := linkFlags(b.opt, p, u, main, importLib)
	linker, _ := b.opt.Tools.VerifiedFile("bin/ld.lld.exe")
	if linker != "" {
		canonical = append(canonical, "--ld-path="+linker)
	}
	elfScript := reproducibleELF(b.opt)
	if elfScript {
		// Include the embedded script's content identity in the action key.
		canonical = append(canonical, "-T", "cpx-"+digest(reproducibleELFScript)+".ld")
	}
	withInputs := func(flags []string, output string, canonical bool) []string {
		args := addInputs(append(flags, "-o", output), inputs, canonical)
		return append(args, libraries...)
	}
	a := b.action(tool, "link", u.name, p, u, withInputs(canonical, main, true))
	a.Inputs = slices.Clone(inputs)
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
	a.Execute = func(ctx context.Context, outputs []string, depfile string) (resultErr error) {
		if witness != "" {
			if err := b.checkCABIHeader(ctx, u, witness, depfile); err != nil {
				return err
			}
		}
		var importLib string
		if len(outputs) > 1 {
			importLib = outputs[1]
		}
		_, flags := linkFlags(b.opt, p, u, outputs[0], importLib)
		if linker != "" {
			path, release, err := platform.ShortProcessPath(linker, b.opt.Tools.Root)
			if err != nil {
				return err
			}
			if release != nil {
				defer func() { resultErr = errors.Join(resultErr, release()) }()
			}
			flags = append(flags, "--ld-path="+path)
		}
		if elfScript {
			script := filepath.Join(filepath.Dir(outputs[0]), "cpx-keep-project-debug.ld")
			if err := os.WriteFile(script, []byte(reproducibleELFScript), 0o600); err != nil {
				return err
			}
			flags = append(flags, "-T", script)
		}
		if err := b.command(ctx, u.dir, tool, withInputs(flags, outputs[0], false)); err != nil {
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
	args, responses, err := b.responseArguments(tool, args)
	defer func() {
		for _, response := range responses {
			_ = os.Remove(response)
		}
	}()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, tool, args...)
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
	var output bytes.Buffer
	cmd.Stderr = &output
	if stdout == nil {
		stdout = &output
	}
	cmd.Stdout = stdout
	if err := platform.RunCommand(ctx, cmd); err != nil {
		if message := strings.TrimSpace(output.String()); message != "" {
			return fmt.Errorf("%s: %w\n%s", filepath.Base(tool), err, message)
		}
		return fmt.Errorf("%s: %w", filepath.Base(tool), err)
	}
	return nil
}
