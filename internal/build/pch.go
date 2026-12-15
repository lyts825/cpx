package build

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/platform"
)

type nativePCH struct {
	task   *nativeTask
	input  actioncache.Input
	verify func() error
}

func resolvePCH(directory, name string) (string, error) {
	if !packageRelative(name) || name == "." {
		return "", fmt.Errorf("expected a package-relative header, got %q", name)
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return "", err
	}
	defer root.Close()
	at := ""
	parts := strings.Split(name, "/")
	for i, part := range parts {
		at = filepath.Join(at, part)
		info, err := root.Lstat(at)
		if err != nil {
			return "", fmt.Errorf("open precompiled header %q: %w", name, err)
		}
		if i == len(parts)-1 && !info.Mode().IsRegular() || i < len(parts)-1 && !info.IsDir() ||
			info.Mode().Type()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("precompiled header %q must be a regular file beneath its package", name)
		}
	}
	return filepath.Join(directory, at), nil
}

func pchLanguage(source string) string {
	switch language := sourceLanguage(source); language {
	case "c", "c++":
		return language
	}
	return ""
}

func pchTextualFlags(u *unit, source string, flags []string) []string {
	if u.pch == "" || pchLanguage(source) == "" {
		return flags
	}
	if clFlags(flags) {
		return append(slices.Clone(flags), "/FI", u.pch)
	}
	return append(slices.Clone(flags), "-include", u.pch)
}

func canUsePCH(u *unit, source string, module *moduleUnit) bool {
	return u.pch != "" && pchLanguage(source) != "" && (module == nil || module.provides == "" && len(module.requires) == 0)
}

func pchSerializationFlags(flags []string) []string {
	return append(flags, "-Xclang", "-fno-pch-timestamp", "-Xclang", "-fmodules-embed-all-files")
}

func (b executor) pchTask(p *plan, u *unit, source, tool string, flags []string,
	configured map[*unit]*nativeTask, all map[string]*nativePCH) (*nativePCH, bool) {
	language := pchLanguage(source)
	if u.pch == "" || language == "" {
		return nil, false
	}
	command := append([]string{u.dir, u.pch, tool}, flags...)
	arguments := actioncache.LogicalArguments(actioncache.Action{Workspace: b.opt.Root, CacheDir: b.opt.CacheDir,
		Directory: u.dir, StagingRoot: b.stage, ImmutableRoots: b.compileRoots(u), Args: command})
	logicalKey := digest(fmt.Sprintf("%q\n%q\n%q", []string{u.key, p.runtime, language}, arguments, u.compileFeatures))
	key := digest(logicalKey + "\x00" + u.dir)
	if existing := all[key]; existing != nil {
		return existing, false
	}
	output := filepath.Join(b.stage, "h", key[:24], "header.pch")
	pch := &nativePCH{input: actioncache.Input{
		Path: output, LogicalPath: b.logical(p, u, "pch-"+language+"-"+logicalKey[:24]+".pch"), Kind: "pch",
	}}
	pch.task = &nativeTask{kind: "pch", name: u.pkg + "/" + u.name + "/" + language}
	pch.task.run = func(ctx context.Context) (bool, error) {
		return b.buildPCH(ctx, p, u, source, language, tool, flags, pch)
	}
	afterConfigure(pch.task, u, configured)
	all[key] = pch
	return pch, true
}

func (b executor) buildPCH(ctx context.Context, p *plan, u *unit, source, language, tool string, flags []string, pch *nativePCH) (bool, error) {
	preamble, err := b.pchPreamble(u.pch, pch.input.Path)
	if err != nil {
		return false, fmt.Errorf("PCH_FAILED: %s (%s): %w", u.key, language, err)
	}
	flags = slices.Clone(flags)
	if preamble != u.pch {
		flags = append(flags, "-include", u.pch)
	}
	flags = pchSerializationFlags(append(flags, "-x", language+"-header"))
	a := b.action(tool, "pch", u.name+"/"+language, p, u, compileArguments(flags, preamble, pch.input.LogicalPath, ""))
	a.RequireTracked = true
	a.StagingRoot = b.stage
	a.Inputs = []actioncache.Input{{Path: u.pch, Kind: "source"}}
	if preamble != u.pch {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: preamble, Kind: "source"})
	}
	for _, header := range u.generatedHeaders() {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: header, Kind: "generated-header"})
	}
	includes, _ := u.compileInterface()
	a.SearchRoots = unique(append([]string{u.dir, filepath.Dir(u.pch)}, includes...))
	// Serialized Clang file identities are location-sensitive. Preserve
	// relocation for the logical command while scoping AST reuse separately.
	a.Settings = append(a.Settings, actioncache.Setting{
		Name: "pch.location-sha256", Value: digest(strings.Join(a.SearchRoots, "\x00")),
	})
	a.ImmutableRoots = b.compileRoots(u)
	if generated, ok := u.syntheticSources[source]; ok {
		a.ImmutableRoots = append(a.ImmutableRoots, generated.root)
		a.Settings = append(a.Settings, generated.settings...)
	}
	a.Outputs = []string{pch.input.Path}
	a.Scan = func(ctx context.Context, dep string) error {
		return b.scanCompileInputs(ctx, u.dir, tool, flags, preamble, dep, false)
	}
	a.Execute = func(ctx context.Context, outputs []string, dep string) error {
		return b.command(ctx, u.dir, tool, compileArguments(flags, preamble, outputs[0], dep))
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return false, fmt.Errorf("PCH_FAILED: %s (%s): %w", u.key, language, err)
	}
	pch.input.Artifact = b.artifact(pch.input.Path)
	pch.verify = result.Verify
	if pch.input.Artifact == nil || pch.verify == nil {
		return false, fmt.Errorf("PCH_FAILED: no verified precompiled header for %s (%s)", u.key, language)
	}
	return result.Hit, nil
}

func (b executor) pchPreamble(header, output string) (string, error) {
	if runtime.GOOS != "windows" || b.opt.Tools.Root == "" {
		return header, nil
	}
	if err := b.scratch.prepare(); err != nil {
		return "", err
	}
	// Clang's driver checks the outer input with host filesystem calls.
	// The frontend reads the real header via the sandbox's read-only VFS
	// overlay, which gives pragma-once headers a stable name across calls.
	// Keep the input directory stable while the action stages its outputs.
	wrapper := filepath.Join(filepath.Dir(output), "input", "preamble.h")
	return wrapper, platform.WriteFile(wrapper, nil, 0o644)
}

func nativePCHFlags(u *unit, flags []string, name string) []string {
	result := make([]string, 0, len(flags)+4)
	for i := 0; i < len(flags); i++ {
		// The C ABI header has already been forced into the PCH with the
		// effective compile flags. Applying it twice changes unguarded input.
		if u.cABI != nil && flags[i] == "-include" && i+1 < len(flags) && flags[i+1] == u.cABI.header {
			i++
			continue
		}
		result = append(result, flags[i])
	}
	return append(result, "-include-pch", name, "-Xclang", "-fno-validate-pch")
}
