package build

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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

func (b executor) probeCompiler(p *plan, u *unit, language string) (string, []string) {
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
	tool, flags := b.nativeCompileFlags(p, &probeUnit, source)
	// The probe itself lives in the native stage. Preserve the package-local
	// quoted lookup it would have had as a package translation unit.
	flags = append(flags, "-iquote", u.dir)
	flags = append(flags, "-fno-color-diagnostics", "-fno-caret-diagnostics", "-ferror-limit=0")
	if !zigToolchain(b.opt.Tools) {
		// Windows Clang's private resource directories are exhaustive.
		flags = append(flags, "-nostdinc")
		flags = append(flags, ideFlags(b.opt.Tools, language)...)
	}
	return tool, flags
}

func probeSource(probe model.Probe, marker string) string {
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

func (b executor) runProbe(ctx context.Context, p *plan, u *unit, header string, probe model.Probe) (string, bool, error) {
	// Each probe's search root contains only its source. Temporary outputs
	// and concurrent probes cannot change the lookup fingerprint.
	namespace := filepath.Base(u.generatedDir)
	pathKey := digest(header + "\x00" + probe.Macro)[:20]
	root := filepath.Join(b.stage, "probe", namespace, pathKey)
	source := filepath.Join(root, "source", "probe.c")
	if probe.Language == "c++" {
		source += "pp"
	}
	marker := "cpx_probe_header_" + pathKey
	if err := os.MkdirAll(filepath.Dir(source), 0o755); err != nil {
		return "", false, err
	}
	if err := os.WriteFile(source, []byte(probeSource(probe, marker)), 0o644); err != nil {
		return "", false, err
	}
	probeUnit := *u
	probeUnit.generatedDir = ""
	tool, flags := b.probeCompiler(p, u, probe.Language)
	guardFlags := scanFlags(flags)
	if probe.Header != "" {
		guardFlags = append(guardFlags, "-D"+probeScan+"=1")
	}
	guardFlags = append(guardFlags, "-Wsystem-headers", "-Werror=date-time", source)
	scanArgs := func(dep string, missing bool) []string {
		mode, target := []string{"-E", "-MD"}, "cpx-probe"
		if missing {
			mode, target = []string{"-M", "-MG"}, probeMissingTarget
		}
		args := append(slices.Clone(guardFlags), mode...)
		return append(args, "-MF", dep, "-MT", target)
	}
	canonical := append(scanArgs("@cpx-probe-dependencies", false), "@cpx-probe-"+probe.Kind+"-v2")
	canonical = append(canonical, scanArgs("@cpx-probe-dependencies", true)...)
	compileArgs := func(output string) []string {
		// Generate target code without passing arbitrary inline assembly
		// directives to an assembler that can read files beyond the depfile.
		return append(slices.Clone(flags), "-S", "-emit-llvm", "-o", output, source)
	}
	var libraries, libraryFiles []string
	var linkTool string
	var linkArgs []string
	var linker string
	if probe.Kind == "compile" {
		canonical = append(canonical, compileArgs("@cpx-probe-llvm")...)
	}
	if probe.Kind == "link" {
		var err error
		libraries, libraryFiles, err = systemLibraries(b.opt.Tools, probe.SystemLibraries)
		if err != nil {
			return "", false, err
		}
		linkPlan := *p
		linkPlan.useCXX, linkPlan.runtimeLibrary = probe.Language == "c++", ""
		probeUnit.kind, probeUnit.cABI = "bin", nil
		linkTool, linkArgs = linkFlags(b.opt, &linkPlan, &probeUnit, "probe.exe", "")
		linker, _ = b.opt.Tools.VerifiedFile("bin/ld.lld.exe")
		if linker != "" {
			linkArgs = append(linkArgs, "--ld-path="+linker)
		}
		canonical = append(canonical, flags...)
		canonical = append(canonical, "-c", source, "-o", "@cpx-probe-object", linkTool)
		canonical = append(canonical, linkArgs...)
		canonical = append(canonical, "-o", "@cpx-probe-program", "@cpx-probe-object")
		canonical = append(canonical, libraries...)
	}
	a := b.action(tool, "configure-"+probe.Kind, u.name+"/"+header+"/"+probe.Macro, p, u, canonical)
	a.StagingRoot = b.stage
	a.RequireTracked, a.DeferOutputs = true, false
	a.MissingDepfileTarget = probeMissingTarget
	a.Inputs = []actioncache.Input{{Path: source, Kind: "source"}}
	for _, header := range probeUnit.generatedHeaders() {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: header, Kind: "generated-header"})
	}
	for _, library := range libraryFiles {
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
			supported, err = b.linkProbe(ctx, u.dir, source, tool, flags, linkTool, linkArgs, libraries, linker, filepath.Dir(outputs[0]), probe.Symbol)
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
	if string(value) != "0" && string(value) != "1" {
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

func (b executor) linkProbe(ctx context.Context, dir, source, tool string, flags []string, linkTool string, linkArgs, libraries []string, linker, output, symbol string) (supported bool, resultErr error) {
	if linker != "" {
		path, release, err := platform.ShortProcessPath(linker, b.opt.Tools.Root)
		if err != nil {
			return false, err
		}
		if release != nil {
			defer func() { resultErr = errors.Join(resultErr, release()) }()
		}
		linkArgs = slices.Clone(linkArgs)
		linkArgs[len(linkArgs)-1] = "--ld-path=" + path
	}
	link := func(baseline bool) (bool, error) {
		args := slices.Clone(flags)
		if baseline {
			args = append(args, "-D"+probeBaseline+"=1")
		}
		object := filepath.Join(output, "probe.o")
		if err := b.command(ctx, dir, tool, compileArguments(args, source, object, "")); err != nil {
			return false, err
		}
		args = append(slices.Clone(linkArgs), "-o", filepath.Join(output, "probe.exe"), object)
		return true, b.command(ctx, dir, linkTool, append(args, libraries...))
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
