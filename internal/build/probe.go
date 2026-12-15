package build

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/platform"
)

const (
	probeBaseline      = "CPX_INTERNAL_PROBE_BASELINE"
	probeScan          = "CPX_INTERNAL_PROBE_SCAN"
	probeMissingTarget = "cpx-probe-missing"
)

func (b executor) probeCompiler(p *plan, u *unit, language string, forIDE bool) (string, []string) {
	probeUnit := *u
	probeUnit.generatedDir = ""
	probeUnit.cABI = nil
	source := "probe.c"
	if language == "c++" {
		source = "probe.cpp"
		if probeUnit.standard == "" {
			probeUnit.standard = newerStandard(p.profile.CXXStandard, newerStandard(u.publicStandard, "c++17"))
		}
	}
	var tool string
	var flags []string
	if forIDE {
		tool, flags = compileFlags(b.opt, p, &probeUnit, source, true)
	} else {
		tool, flags = b.nativeCompileFlags(p, &probeUnit, source)
	}
	// The probe itself lives in the native stage. Preserve the package-local
	// quoted lookup it would have had as a package translation unit.
	if b.opt.Tools.CL() {
		return tool, append(flags, "/I", u.dir)
	}
	flags = append(flags, "-iquote", u.dir)
	if b.opt.Tools.HostGNU() {
		// Read constant results from ordinary native objects, never LTO IR.
		return tool, append(flags, "-fno-lto", "-fdiagnostics-color=never")
	}
	flags = append(flags, "-fno-color-diagnostics", "-fno-caret-diagnostics", "-ferror-limit=0")
	if !zigToolchain(b.opt.Tools) {
		// Windows Clang's private resource directories are exhaustive.
		flags = append(flags, "-nostdinc")
		if !forIDE {
			flags = append(flags, ideFlags(b.opt.Tools, language)...)
		}
	}
	return tool, flags
}

func probeSource(probe model.Probe, marker string) string {
	if staticProbe(probe.Kind) {
		return staticProbeSource(probe, marker)
	}
	if probe.Kind == "compile" {
		return probe.Code + "\n"
	}
	var source strings.Builder
	if probe.Header != "" {
		fmt.Fprintf(&source, "#if __has_include(<%s>)\n#ifdef %s\n%s\n#endif\n#undef %s\n#include <%s>\n", probe.Header, probeScan, marker, probeScan, probe.Header)
	}
	if probe.Kind == "link" {
		if probe.Header == "" {
			if probe.Language == "c++" {
				source.WriteString("extern \"C\" ")
			} else {
				source.WriteString("extern ")
			}
			fmt.Fprintf(&source, "void %s(void);\n", probe.Symbol)
		}
		fmt.Fprintf(&source, "#ifndef %s\nstatic __typeof__(&%s) volatile cpx_probe_address = &%s;\n#endif\n", probeBaseline, probe.Symbol, probe.Symbol)
	}
	if probe.Header != "" {
		source.WriteString("#endif\n")
	}
	if probe.Kind == "link" {
		fmt.Fprintf(&source, "int main(void) {\n#ifdef %s\nreturn 0;\n#else\nreturn cpx_probe_address == 0;\n#endif\n}\n", probeBaseline)
	}
	return source.String()
}

func probeSettings(config model.Configure, probe model.Probe) []actioncache.Setting {
	settings := []actioncache.Setting{
		{Name: "configure.header", Value: config.Header},
		{Name: "configure.public", Value: strconv.FormatBool(config.Public)},
		{Name: "probe.macro", Value: probe.Macro},
		{Name: "probe.kind", Value: probe.Kind},
		{Name: "probe.language", Value: probe.Language},
		{Name: "probe.header", Value: probe.Header},
		{Name: "probe.symbol", Value: probe.Symbol},
		{Name: "probe.style", Value: probeOutputStyle(probe)},
		{Name: "probe.code-sha256", Value: digest(probe.Code)},
		{Name: "probe.system-libraries", Value: strings.Join(probe.SystemLibraries, ", ")},
	}
	if probe.Type != "" {
		settings = append(settings, actioncache.Setting{Name: "probe.type", Value: probe.Type})
	}
	if probe.ByteOrder != "" {
		settings = append(settings, actioncache.Setting{Name: "probe.byte-order", Value: probe.ByteOrder})
	}
	return settings
}

func probeOutputStyle(probe model.Probe) string {
	if probe.Kind == "sizeof" {
		return ""
	}
	return cmp.Or(probe.Style, "01")
}

type probeLinkCommand struct {
	tool         string
	arguments    func(object, output string) []string
	libraryFiles []string
}

func (b executor) probeLinkCommand(p *plan, u *unit, probe model.Probe) (probeLinkCommand, error) {
	libraries, libraryFiles, err := systemLibraries(b.opt.Tools, probe.SystemLibraries)
	if err != nil {
		return probeLinkCommand{}, err
	}
	linkPlan := *p
	linkPlan.useCXX, linkPlan.runtimeLibrary = probe.Language == "c++", ""
	probeUnit := *u
	probeUnit.kind, probeUnit.cABI, probeUnit.subsystem = "bin", nil, "console"
	if b.opt.Target == model.MSVCTarget {
		return probeLinkCommand{tool: b.opt.Tools.Linker, libraryFiles: libraryFiles,
			arguments: func(object, output string) []string {
				inputs := []linkInput{{Input: actioncache.Input{Path: object}}}
				_, args := msvcLinkArguments(b.opt, &linkPlan, &probeUnit, output, "", inputs, libraries, false)
				return args
			}}, nil
	}
	tool, flags := linkFlags(b.opt, &linkPlan, &probeUnit, "probe.exe", "")
	linker, _ := b.opt.Tools.VerifiedFile("bin/ld.lld.exe")
	if linker != "" {
		flags = append(flags, "--ld-path="+linker)
	}
	return probeLinkCommand{tool: tool, libraryFiles: libraryFiles,
		arguments: func(object, output string) []string {
			args := append(slices.Clone(flags), "-o", output, object)
			return append(args, libraries...)
		}}, nil
}

func probeGuardFlags(flags []string, probe model.Probe, source string) []string {
	guard := scanFlags(flags)
	if probe.Header != "" && !staticProbe(probe.Kind) {
		guard = append(guard, "-D"+probeScan+"=1")
	}
	return append(guard, "-Wsystem-headers", "-Werror=date-time", source)
}

func probeCompileArguments(flags []string, source, output string) []string {
	// Generate target code without passing arbitrary inline assembly
	// directives to an assembler that can read files beyond the depfile.
	return append(slices.Clone(flags), "-S", "-emit-llvm", "-o", output, source)
}

func probeKey(config model.Configure, probe model.Probe) string {
	return digest(config.Header + "\x00" + probe.Macro)[:20]
}

func (b executor) probeRoot(u *unit, config model.Configure, probe model.Probe) string {
	return filepath.Join(b.stage, "probe", filepath.Base(u.generatedDir), probeKey(config, probe))
}

func (b executor) runProbe(ctx context.Context, p *plan, u *unit, config model.Configure, probe model.Probe) (string, bool, error) {
	// Each probe's search root contains only its source. Temporary outputs
	// and concurrent probes cannot change the lookup fingerprint.
	root := b.probeRoot(u, config, probe)
	source := filepath.Join(root, "source", "probe.c")
	if probe.Language == "c++" {
		source += "pp"
	}
	marker := "cpx_probe_header_" + probeKey(config, probe)
	if b.opt.Tools.CL() || b.opt.Tools.HostGNU() {
		return b.runLocalProbe(ctx, p, u, config, probe, root, source, marker)
	}
	static := staticProbe(probe.Kind)
	if err := platform.WriteFile(source, []byte(probeSource(probe, marker)), 0o644); err != nil {
		return "", false, err
	}
	probeUnit := *u
	probeUnit.generatedDir = ""
	tool, flags := b.probeCompiler(p, u, probe.Language, false)
	guardFlags := probeGuardFlags(flags, probe, source)
	scanArgs := func(dep string, missing bool) []string {
		mode, target := []string{"-E", "-MD"}, "cpx-probe"
		if missing {
			mode, target = []string{"-M", "-MG"}, probeMissingTarget
		}
		args := append(slices.Clone(guardFlags), mode...)
		return append(args, "-MF", dep, "-MT", target)
	}
	canonical := append(scanArgs("@cpx-probe-dependencies", false), "@cpx-probe-"+probe.Kind+"-v2")
	if !static {
		canonical = append(canonical, scanArgs("@cpx-probe-dependencies", true)...)
	}
	compileArgs := func(output string) []string {
		return probeCompileArguments(flags, source, output)
	}
	var link probeLinkCommand
	if probe.Kind == "compile" || static {
		canonical = append(canonical, compileArgs("@cpx-probe-llvm")...)
	}
	if probe.Kind == "link" {
		var err error
		link, err = b.probeLinkCommand(p, u, probe)
		if err != nil {
			return "", false, err
		}
		canonical = append(canonical, flags...)
		canonical = append(canonical, "-c", source, "-o", "@cpx-probe-object", link.tool)
		canonical = append(canonical, link.arguments("@cpx-probe-object", "@cpx-probe-program")...)
	}
	a := b.action(tool, "configure-"+probe.Kind, u.name+"/"+config.Header+"/"+probe.Macro, p, u, canonical)
	a.Settings = append(a.Settings, probeSettings(config, probe)...)
	a.StagingRoot = b.stage
	a.RequireTracked, a.DeferOutputs = true, false
	a.MissingDepfileTarget = probeMissingTarget
	a.Inputs = []actioncache.Input{{Path: source, Kind: "source"}}
	for _, header := range probeUnit.generatedHeaders() {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: header, Kind: "generated-header"})
	}
	for _, library := range link.libraryFiles {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: library, Kind: "system-library"})
	}
	includes, _ := probeUnit.compileInterface()
	a.SearchRoots = append([]string{u.dir}, includes...)
	a.ImmutableRoots = b.compileRoots(u)
	resultFile := filepath.Join(root, "result", "value")
	a.Outputs = []string{resultFile}
	scan := func(ctx context.Context, dep string, output io.Writer) (bool, error) {
		var audit datePragmaAudit
		err := b.commandOutput(ctx, u.dir, tool, scanArgs(dep, false), io.MultiWriter(output, &audit))
		audit.finishLine()
		if audit.suppressed {
			return false, fmt.Errorf("%w: compiler input disables the diagnostic", actioncache.ErrTimeMacro)
		}
		if err == nil {
			return true, nil
		}
		if static {
			return false, err
		}
		if probeMissingInclude(ctx, err) {
			// A fatal missing include aborts Clang before it writes the
			// normal depfile. -MG records remaining lookups and inputs.
			second := b.commandOutput(ctx, u.dir, tool, scanArgs(dep, true), io.Discard)
			if second != nil && !probeCompileRejected(ctx, second) {
				return false, second
			}
			return false, nil
		}
		if probeCompileRejected(ctx, err) {
			// #error keeps Clang's complete depfile even on exit 1.
			return false, nil
		}
		return false, err
	}
	a.Scan = func(ctx context.Context, dep string) error {
		_, err := scan(ctx, dep, io.Discard)
		return err
	}
	a.Execute = func(ctx context.Context, outputs []string, dep string) error {
		if static {
			if _, err := scan(ctx, dep, io.Discard); err != nil {
				return err
			}
			irPath := filepath.Join(filepath.Dir(outputs[0]), "probe.ll")
			if err := b.command(ctx, u.dir, tool, compileArgs(irPath)); err != nil {
				return err
			}
			ir, err := os.ReadFile(irPath)
			if err != nil {
				return err
			}
			value, err := readStaticProbeResult(probe, marker, string(ir))
			if err != nil {
				return err
			}
			return os.WriteFile(outputs[0], []byte(value), 0o644)
		}
		header := probe.Header == ""
		var accepted bool
		var err error
		if probe.Header == "" {
			accepted, err = scan(ctx, dep, io.Discard)
		} else {
			header, err = probeHeaderPresent(ctx, marker, func(out io.Writer) error {
				var err error
				accepted, err = scan(ctx, dep, out)
				return err
			})
		}
		if err != nil {
			return err
		}
		supported := header && accepted
		if probe.Kind == "compile" && accepted {
			ir := filepath.Join(filepath.Dir(outputs[0]), "probe.ll")
			err := b.command(ctx, u.dir, tool, compileArgs(ir))
			if err != nil && !probeCompileRejected(ctx, err) {
				return err
			}
			supported = err == nil
		}
		if probe.Kind == "link" && supported {
			supported, err = b.linkProbe(ctx, u.dir, source, tool, flags, link, filepath.Dir(outputs[0]), probe.Symbol)
			if err != nil {
				return err
			}
		}
		value := "0"
		if supported {
			value = "1"
		}
		return os.WriteFile(outputs[0], []byte(value), 0o644)
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return "", false, err
	}
	value, err := os.ReadFile(resultFile)
	if err != nil {
		return "", false, err
	}
	if !validProbeResult(probe.Kind, string(value)) {
		return "", false, fmt.Errorf("invalid verified probe result %q", value)
	}
	return string(value), result.Hit, nil
}

func probeHeaderPresent(ctx context.Context, marker string, run func(io.Writer) error) (bool, error) {
	reader, writer := io.Pipe()
	finished := make(chan error, 1)
	go func() {
		err := run(writer)
		writer.Close()
		finished <- err
	}()
	defer reader.Close()
	buffer := bufio.NewReader(reader)
	found := false
	for {
		line, partial, err := buffer.ReadLine()
		if err != nil {
			break
		}
		if !partial && strings.TrimSpace(string(line)) == marker {
			found = true
		}
	}
	return found, errors.Join(ctx.Err(), <-finished)
}

var probeSourceError = regexp.MustCompile(`^.+:[0-9]+:[0-9]+: error: .+$`)
var probeAbsentInclude = regexp.MustCompile(`^.+:[0-9]+:[0-9]+: fatal error: '.+' file not found$`)

func normalProbeExit(ctx context.Context, err error) bool {
	var exit *exec.ExitError
	return ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1
}

func probeCompileRejected(ctx context.Context, err error) bool {
	if !normalProbeExit(ctx, err) {
		return false
	}
	found := false
	for _, line := range strings.Split(err.Error(), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if probeSourceError.MatchString(line) {
			_, detail, _ := strings.Cut(line, ": error: ")
			if strings.Contains(detail, "[-Wdate-time]") || strings.Contains(detail, "[-Werror,-Wdate-time]") || detail == "FileNotFound" || detail == "AccessDenied" || strings.HasPrefix(detail, "unable to ") {
				return false
			}
			found = true
		} else if strings.Contains(line, ": fatal error:") || strings.HasPrefix(line, "error:") || strings.Contains(line, ": error:") {
			return false
		}
	}
	return found
}

func probeMissingInclude(ctx context.Context, err error) bool {
	if !normalProbeExit(ctx, err) {
		return false
	}
	for _, line := range strings.Split(err.Error(), "\n") {
		if probeAbsentInclude.MatchString(strings.TrimSuffix(line, "\r")) {
			return true
		}
	}
	return false
}

func probeUndeclared(ctx context.Context, err error, symbol string) bool {
	if !probeCompileRejected(ctx, err) {
		return false
	}
	for _, line := range strings.Split(err.Error(), "\n") {
		if probeSourceError.MatchString(strings.TrimSuffix(line, "\r")) && !strings.Contains(line, "use of undeclared identifier '"+symbol+"'") {
			return false
		}
	}
	return true
}

func probeUndefined(ctx context.Context, err error, symbol string) bool {
	if !normalProbeExit(ctx, err) {
		return false
	}
	found := false
	for _, line := range strings.Split(err.Error(), "\n") {
		_, name, undefined := strings.Cut(line, "undefined symbol: ")
		if undefined {
			name = strings.Trim(strings.TrimSpace(name), "'\"")
			if name != symbol && name != "_"+symbol && name != "__imp_"+symbol {
				return false
			}
			found = true
		} else if strings.Contains(line, "error:") && !strings.Contains(line, "linker command failed with exit code 1") {
			return false
		}
	}
	return found
}

func (b executor) linkProbe(ctx context.Context, dir, source, tool string, flags []string, cmd probeLinkCommand, output, symbol string) (supported bool, resultErr error) {
	link := func(baseline bool) (bool, error) {
		args := slices.Clone(flags)
		if baseline {
			args = append(args, "-D"+probeBaseline+"=1")
		}
		object := filepath.Join(output, "probe.o")
		if err := b.command(ctx, dir, tool, compileArguments(args, source, object, "")); err != nil {
			return false, err
		}
		return true, b.command(ctx, dir, cmd.tool, cmd.arguments(object, filepath.Join(output, "probe.exe")))
	}
	linked, err := link(false)
	if err == nil {
		return true, nil
	}
	if linked && !probeUndefined(ctx, err, symbol) || !linked && !probeUndeclared(ctx, err, symbol) {
		return false, err
	}
	// Require the same compiler, target runtime and libraries to link a
	// control program before accepting an absent symbol as a negative result.
	if _, err := link(true); err != nil {
		return false, fmt.Errorf("linker control program: %w", err)
	}
	return false, nil
}
