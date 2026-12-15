package build

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/timings"
)

type compileCommand struct {
	Directory string   `json:"directory"`
	File      string   `json:"file"`
	Output    string   `json:"output,omitempty"`
	Arguments []string `json:"arguments"`
}

type debugPathMaps struct {
	Format   int               `json:"format"`
	Target   string            `json:"target"`
	Profile  string            `json:"profile"`
	Mappings map[string]string `json:"mappings"`
}

func syncIDE(ctx context.Context, opt Options, work string, plans []*plan, generated *generatedInputs) error {
	return syncIDEAnd(ctx, opt, work, plans, generated, nil)
}

func syncIDEAnd(ctx context.Context, opt Options, work string, plans []*plan, generated *generatedInputs, activateView func() error) error {
	defer timings.Start(ctx, timings.IDE)()
	if err := makeBuildDirectory(work); err != nil {
		return err
	}
	debugMaps := debugPathMaps{Format: 1, Target: opt.Target, Profile: opt.Profile,
		Mappings: map[string]string{actioncache.WorkspacePath: opt.Root}}
	b := executor{opt: opt}
	for _, root := range b.toolchainRoot() {
		debugMaps.Mappings[root.LogicalPath] = root.Path
	}
	if err := syncGeneratedHeaders(ctx, opt, work, plans, debugMaps.Mappings); err != nil {
		return err
	}
	for _, p := range plans {
		for _, u := range p.units {
			for _, root := range b.compilePathMaps(u) {
				if _, present := debugMaps.Mappings[root.LogicalPath]; !present {
					debugMaps.Mappings[root.LogicalPath] = root.Path
				}
			}
			for _, source := range u.syntheticSources {
				debugMaps.Mappings[source.root.LogicalPath] = source.root.Path
			}
		}
	}
	commands, err := ideCommands(ctx, opt, work, plans)
	if err != nil {
		return err
	}
	commands = append(commands, ideMappedHeaderCommands(opt, plans)...)
	generatorCommands, err := ideGeneratorCommands(ctx, opt, work, plans)
	if err != nil {
		return err
	}
	commands = append(commands, generatorCommands...)
	probes, err := ideProbeCommands(ctx, opt, work, plans)
	if err != nil {
		return err
	}
	commands = append(commands, probes...)
	witnesses, err := ideCABICommands(ctx, opt, work, plans)
	if err != nil {
		return err
	}
	commands = append(commands, witnesses...)
	publish := func() error {
		if err := generated.verify(ctx); err != nil {
			return err
		}
		return publishIDE(ctx, work, commands, debugMaps, activateView)
	}
	if opt.DeferView != nil {
		opt.DeferView(publish)
		return nil
	}
	return publish()
}

func ideMappedHeaderCommands(opt Options, plans []*plan) []compileCommand {
	var commands []compileCommand
	seen := make(map[string]bool)
	for _, p := range plans {
		for _, u := range p.units {
			if u.kind != "header-only" {
				continue
			}
			header := *u
			header.standard = cmp.Or(u.publicStandard, p.profile.CXXStandard, "c++20")
			paths := u.declaredHeaders(false)
			for _, alias := range slices.Sorted(maps.Keys(u.headerMap)) {
				paths = append(paths, filepath.Join(u.mappedHeaders.Path, filepath.FromSlash(alias)))
			}
			for _, source := range paths {
				language := "c"
				switch strings.ToLower(filepath.Ext(source)) {
				case ".hh", ".hpp", ".hxx":
					language = "c++"
				case ".h":
					if u.publicStandard != "" {
						language = "c++"
					}
				default:
					continue
				}
				tool, flags := compileLanguageFlags(opt, p, &header, source, language+"-header", true)
				args := append([]string{tool}, flags...)
				args = append(args, syntaxOnlyFlag(opt.Tools), source)
				key := strings.Join(append([]string{u.dir}, args...), "\x00")
				if !seen[key] {
					seen[key] = true
					commands = append(commands, compileCommand{Directory: u.dir, File: source, Arguments: args})
				}
			}
		}
	}
	return commands
}

func ideCABICommands(ctx context.Context, opt Options, work string, plans []*plan) ([]compileCommand, error) {
	b := executor{opt: opt}
	var commands []compileCommand
	seen := make(map[string]bool)
	for _, p := range plans {
		for _, u := range p.units {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if u.cABI == nil {
				continue
			}
			interfaces := []bool{false}
			if cABIProducerDiffers(u) {
				interfaces = append(interfaces, true)
			}
			for _, producer := range interfaces {
				tool, args := opt.Tools.CC, b.cABICompilerArgs(u, producer)
				if zigToolchain(opt.Tools) {
					var prefix []string
					tool, prefix = zigIDECommand(opt.Tools, "c", "0")
					args = append(prefix, args[len(opt.Tools.CCArgs):]...)
					args = append(args, ideFlags(opt.Tools, "c")...)
				}
				key := digest(strings.Join(append([]string{u.dir, tool}, args...), "\x00"))
				source := filepath.Join(work, "ide-c-abi", opt.Target, opt.Profile, u.cABI.key[:24], key[:20], "witness.c")
				if seen[source] {
					continue
				}
				seen[source] = true
				if err := platform.WriteFile(source, []byte(u.cABI.source()), 0o644); err != nil {
					return nil, err
				}
				args = append(args, "-fsyntax-only", source)
				commands = append(commands, compileCommand{Directory: u.dir, File: source, Arguments: append([]string{tool}, args...)})
			}
		}
	}
	return commands, nil
}

func ideProbeCommands(ctx context.Context, opt Options, work string, plans []*plan) ([]compileCommand, error) {
	b := executor{opt: opt}
	var commands []compileCommand
	seen := make(map[string]bool)
	base := filepath.Join(work, "ide-probes", opt.Target, opt.Profile)
	for _, p := range plans {
		for _, u := range p.units {
			for _, config := range u.configure {
				visibility := "private"
				if config.Public {
					visibility = "public"
				}
				for _, probe := range config.Probes {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					pathKey := probeKey(config, probe)
					macro := probe.Macro[:min(len(probe.Macro), 24)]
					dir := filepath.Join(base, digest(u.generatedDir)[:20], visibility+"-"+cmp.Or(probeOutputStyle(probe), "decimal"), macro+"-"+pathKey)
					if seen[dir] {
						continue
					}
					seen[dir] = true
					added, err := b.ideProbe(p, u, probe, dir, "cpx_probe_header_"+pathKey)
					if err != nil {
						return nil, fmt.Errorf("export probe %s/%s/%s: %w", u.key, config.Header, probe.Macro, err)
					}
					commands = append(commands, added...)
				}
			}
		}
	}
	return commands, nil
}

func (b executor) ideProbe(p *plan, u *unit, probe model.Probe, dir, marker string) ([]compileCommand, error) {
	source := filepath.Join(dir, "probe.c")
	if probe.Language == "c++" {
		source += "pp"
	}
	local := b.opt.Tools.CL() || b.opt.Tools.HostGNU()
	text := probeSource(probe, marker)
	if local {
		text = localProbeSource(probe, marker)
	}
	if err := platform.WriteFile(source, []byte(text), 0o644); err != nil {
		return nil, err
	}
	tool, flags := b.probeCompiler(p, u, probe.Language, true)
	command := func(file, output, tool string, args []string) compileCommand {
		return compileCommand{Directory: u.dir, File: file, Output: output, Arguments: append([]string{tool}, args...)}
	}
	if local && probe.Kind != "link" {
		object := filepath.Join(dir, "probe.o")
		return []compileCommand{command(source, object, tool, compileArguments(flags, source, object, ""))}, nil
	}
	switch probe.Kind {
	case "header":
		output := filepath.Join(dir, "probe.i")
		args := append(probeGuardFlags(flags, probe, source), "-E", "-o", output)
		return []compileCommand{command(source, output, tool, args)}, nil
	case "compile", "sizeof", "endian", "define":
		output := filepath.Join(dir, "probe.ll")
		return []compileCommand{command(source, output, tool, probeCompileArguments(flags, source, output))}, nil
	case "link":
		link, err := b.probeLinkCommand(p, u, probe)
		if err != nil {
			return nil, err
		}
		object, output := filepath.Join(dir, "probe.o"), filepath.Join(dir, "probe.exe")
		return []compileCommand{
			command(source, object, tool, compileArguments(flags, source, object, "")),
			command(object, output, link.tool, link.arguments(object, output)),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported probe kind %q", probe.Kind)
	}
}

func ideCommands(ctx context.Context, opt Options, work string, plans []*plan) ([]compileCommand, error) {
	commands := []compileCommand{}
	var artifactCommands []compileCommand
	objects := make(map[string]string)
	pchCommands := make(map[string]bool)
	base := filepath.Join(work, "ide-objects", opt.Target, opt.Profile)
	linker, _ := opt.Tools.VerifiedFile("bin/ld.lld.exe")
	var linkScript string
	for i, p := range plans {
		domain := filepath.Join(base, fmt.Sprintf("%d-%s", i, storageStem(p.root)))
		for _, u := range p.units {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			main, implib := outputNames(opt.Target, u)
			if u.prebuilt != nil {
				u.output, u.importLibrary = u.prebuilt.file(u.prebuilt.component.Library), u.prebuilt.file(u.prebuilt.component.ImportLibrary)
				continue
			}
			if main == "" {
				continue
			}
			if u.kind == "staticlib" && u != p.root {
				main = filepath.Join("archive", storageStem(u), filepath.Base(main))
			}
			u.output = filepath.Join(domain, main)
			if implib != "" {
				u.importLibrary = filepath.Join(domain, implib)
				if err := os.MkdirAll(filepath.Dir(u.importLibrary), 0o755); err != nil {
					return nil, err
				}
			}
			inputs := make([]actioncache.Input, 0, len(u.sources))
			for _, source := range u.sources {
				tool, flags := compileFlags(opt, p, u, source, true)
				module := p.moduleSource(u, source)
				refs := p.moduleReferences(module)
				if !opt.Tools.HostGNU() && !opt.Tools.CL() && canUsePCH(u, source, module) {
					command := idePCHCommand(opt, p, u, source, base)
					if !pchCommands[command.Output] {
						pchCommands[command.Output] = true
						artifactCommands = append(artifactCommands, command)
					}
				}
				flags = append(flags, refs.actual...)
				if module != nil && module.provides != "" {
					flags = append(flags, "-x", "c++-module")
				}
				flags = pchTextualFlags(u, source, flags)
				key := strings.Join(append([]string{u.dir, source, tool}, flags...), "\x00")
				object := objects[key]
				if object == "" {
					object = filepath.Join(base, "o", digest(key)[:20], u.objectName(source))
					objects[key] = object
					args := compileArguments(flags, source, object, "")
					commands = append(commands, compileCommand{
						Directory: u.dir, File: source, Output: object, Arguments: append([]string{tool}, args...),
					})
				}
				inputs = append(inputs, actioncache.Input{Path: object, Kind: "object"})
			}
			var tool string
			var args []string
			if u.kind == "staticlib" {
				tool, args = opt.Tools.AR, archiveArguments(opt, u.output, inputs, false)
			} else {
				if linkScript == "" && reproducibleELF(opt) {
					linkScript = filepath.Join(base, "cpx-"+digest(reproducibleELFScript)+".ld")
					if err := platform.WriteFile(linkScript, []byte(reproducibleELFScript), 0o644); err != nil {
						return nil, err
					}
				}
				linkInputs, systems := plannedLinkInputs(p, u, inputs)
				libraries, _, err := systemLibraries(opt.Tools, systems)
				if err != nil {
					return nil, fmt.Errorf("link %s: %w", u.key, err)
				}
				tool, args = linkArguments(opt, p, u, u.output, u.importLibrary, linker, linkScript, linkInputs, libraries, false)
			}
			// An artifact command belongs to its input object. A source-file
			// entry would compete with that source's clang tooling command.
			artifactCommands = append(artifactCommands, compileCommand{
				Directory: u.dir, File: inputs[0].Path, Output: u.output, Arguments: append([]string{tool}, args...),
			})
		}
	}
	slices.SortStableFunc(commands, func(a, b compileCommand) int { return strings.Compare(a.File, b.File) })
	commands = append(commands, artifactCommands...)
	for _, cmd := range commands {
		if err := os.MkdirAll(filepath.Dir(cmd.Output), 0o755); err != nil {
			return nil, err
		}
	}
	return commands, nil
}

func publishIDE(ctx context.Context, work string, commands []compileCommand, debugMaps debugPathMaps, activateView func() error) (resultErr error) {
	state := filepath.Dir(work)
	dest, backup := filepath.Join(state, "ide"), filepath.Join(work, "ide-previous")
	release, err := platform.LeaseFile(ctx, filepath.Join(state, "leases", "ide.lock"), platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	hasDest, err := platform.RecoverDirectory(dest, backup)
	if err != nil {
		return err
	}
	if hasDest {
		unchanged := true
		for _, file := range []struct {
			name  string
			value any
		}{
			{"compile_commands.json", commands},
			{"debug-maps.json", debugMaps},
		} {
			var encoded bytes.Buffer
			encoder := json.NewEncoder(&encoded)
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(file.value); err != nil {
				return err
			}
			existing, err := os.ReadFile(filepath.Join(dest, file.name))
			if err != nil || !bytes.Equal(existing, encoded.Bytes()) {
				unchanged = false
				break
			}
		}
		if unchanged {
			if activateView != nil {
				return activateView()
			}
			return nil
		}
	}
	stage, err := os.MkdirTemp(work, "ide-stage-")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(stage)) }()
	if hasDest {
		// Keep earlier generated headers and any other tools' IDE files
		// available when publishing the two cpx documents together.
		if err := os.CopyFS(stage, os.DirFS(dest)); err != nil {
			return err
		}
	}
	for _, file := range []struct {
		name  string
		value any
	}{
		{"compile_commands.json", commands},
		{"debug-maps.json", debugMaps},
	} {
		if err := platform.AtomicWrite(filepath.Join(stage, file.name), 0o644, func(out io.Writer) error {
			encoder := json.NewEncoder(out)
			encoder.SetIndent("", "  ")
			return encoder.Encode(file.value)
		}); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return platform.PublishDirectoryAnd(stage, dest, backup, hasDest, activateView)
}
