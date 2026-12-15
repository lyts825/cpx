package build

import (
	"context"
	"debug/elf"
	"debug/pe"
	"encoding/binary"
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

// GCC reports absent includes as fatal diagnostics. Require a source location
// so a missing compiler helper is not mistaken for an optional header. MSVC
// localizes diagnostics, but keeps the source location and numeric code.
var gccMissingInclude = regexp.MustCompile(`(?m)^.+:[0-9]+:[0-9]+: fatal error: .+: No such file or directory\r?$`)
var clSourceError = regexp.MustCompile(`(?m)^.+\([0-9]+(?:,[0-9]+)?\)\s*:\s*.*\bC(?:1083|1189|[23][0-9]{3})\s*:`)

func localProbeRejected(ctx context.Context, err error, cl bool) bool {
	if cl {
		return clSourceError.MatchString(err.Error())
	}
	return probeCompileRejected(ctx, err) || probeMissingInclude(ctx, err) ||
		normalProbeExit(ctx, err) && gccMissingInclude.MatchString(err.Error())
}

// A native compiler need not emit LLVM IR. Put a fixed-width value in an
// isolated object section so that configuration never executes project code.
func localProbeSource(probe model.Probe, marker string) string {
	if probe.Kind == "compile" {
		return probe.Code + "\n"
	}
	var text strings.Builder
	if probe.Header != "" {
		if probe.Kind == "header" || probe.Kind == "link" {
			fmt.Fprintf(&text, "#if __has_include(<%s>)\n#include <%s>\n#define %s 1\n#else\n#define %s 0\n#endif\n", probe.Header, probe.Header, marker, marker)
		} else {
			fmt.Fprintf(&text, "#include <%s>\n", probe.Header)
		}
	}
	value := marker
	switch probe.Kind {
	case "link":
		text.WriteString("#include <stdint.h>\n")
		if probe.Header == "" {
			if probe.Language == "c++" {
				text.WriteString("extern \"C\" ")
			}
			fmt.Fprintf(&text, "void %s(void);\n", probe.Symbol)
		}
		fmt.Fprintf(&text, "int main(void) {\n#ifdef %s\nreturn 0;\n#else\n", probeBaseline)
		fmt.Fprintf(&text, "volatile uintptr_t address = (uintptr_t)&%s;\nreturn address == 0;\n#endif\n}\n", probe.Symbol)
		return text.String()
	case "sizeof":
		value = "sizeof(" + probe.Type + ")"
	case "define":
		fmt.Fprintf(&text, "#ifdef %s\n#define %s 1\n#else\n#define %s 0\n#endif\n", probe.Symbol, marker, marker)
	case "endian":
		value = "1"
	}
	text.WriteString("#ifdef _MSC_VER\n#pragma section(\".cpxchk\",read,write)\n__declspec(allocate(\".cpxchk\"))\n#else\n__attribute__((section(\".cpxchk\"),used))\n#endif\n")
	fmt.Fprintf(&text, "unsigned long long %s = %s;\n", staticProbeSymbol(marker), value)
	return text.String()
}

func readLocalConstant(path string, probe model.Probe, windows bool) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var section io.Reader
	if windows {
		obj, err := pe.NewFile(file)
		if err != nil {
			return "", err
		}
		if s := obj.Section(".cpxchk"); s != nil {
			section = s.Open()
		}
	} else {
		obj, err := elf.NewFile(file)
		if err != nil {
			return "", err
		}
		if s := obj.Section(".cpxchk"); s != nil {
			section = s.Open()
		}
	}
	if section == nil {
		return "", errors.New("native probe object has no .cpxchk section")
	}
	var buf [8]byte
	if _, err := io.ReadFull(section, buf[:]); err != nil {
		return "", err
	}
	if probe.Kind == "endian" {
		if (buf[0] == 1) == (probe.ByteOrder == "little") {
			return "1", nil
		}
		return "0", nil
	}
	// The native targets supported by cpx are both x86-64.
	return strconv.FormatUint(binary.LittleEndian.Uint64(buf[:]), 10), nil
}

func (b executor) runLocalProbe(ctx context.Context, p *plan, u *unit, config model.Configure, probe model.Probe, root, source, marker string) (string, bool, error) {
	if err := platform.WriteFile(source, []byte(localProbeSource(probe, marker)), 0644); err != nil {
		return "", false, err
	}
	tool, flags := b.probeCompiler(p, u, probe.Language, false)
	var link probeLinkCommand
	if probe.Kind == "link" {
		var err error
		link, err = b.probeLinkCommand(p, u, probe)
		if err != nil {
			return "", false, err
		}
	}
	a := b.action(tool, "configure-"+probe.Kind, u.name+"/"+config.Header+"/"+probe.Macro, p, u, flags)
	a.Settings = append(a.Settings, probeSettings(config, probe)...)
	a.StagingRoot, a.DeferOutputs = b.stage, false
	a.UncachedReason = "native compiler probes depend on local headers and libraries"
	a.Inputs = []actioncache.Input{{Path: source, Kind: "source"}}
	a.Outputs = []string{filepath.Join(root, "result", "value")}
	var value string
	a.Execute = func(ctx context.Context, outputs []string, _ string) error {
		out := filepath.Dir(outputs[0])
		object := filepath.Join(out, "probe.o")
		check := func(args []string) error {
			if probe.Kind == "compile" {
				return b.command(ctx, u.dir, tool, append(slices.Clone(args), syntaxOnlyFlag(b.opt.Tools), source))
			}
			if err := b.command(ctx, u.dir, tool, compileArguments(args, source, object, "")); err != nil {
				return err
			}
			if probe.Kind == "link" {
				return b.command(ctx, u.dir, link.tool, link.arguments(object, filepath.Join(out, "probe.exe")))
			}
			return nil
		}
		value = "1"
		if err := check(flags); err != nil {
			var exit *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() <= 0 {
				return err
			}
			switch probe.Kind {
			case "compile", "header":
				if !localProbeRejected(ctx, err, b.opt.Tools.CL()) {
					return err
				}
			case "link":
				// Only a missing declaration or unresolved symbol may be a
				// negative result. Confirm the same libraries work without it.
				if !strings.Contains(err.Error(), probe.Symbol) {
					return err
				}
				if err := check(append(slices.Clone(flags), "-D"+probeBaseline+"=1")); err != nil {
					return fmt.Errorf("linker control program: %w", err)
				}
			default:
				return err
			}
			value = "0"
		} else if probe.Kind != "compile" && probe.Kind != "link" {
			var err error
			value, err = readLocalConstant(object, probe, model.OSForTarget(b.opt.Target) == "windows")
			if err != nil {
				return err
			}
		}
		if !validProbeResult(probe.Kind, value) {
			return fmt.Errorf("invalid native probe result %q", value)
		}
		return os.WriteFile(outputs[0], []byte(value), 0644)
	}
	_, err := b.runAction(ctx, a)
	return value, false, err
}
