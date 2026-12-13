package build

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"cpx/internal/actioncache"
)

// Query the actual compiler on demand, never assume a project-specific
// macro is absent. A failed probe keeps the compile uncached. This does
// not compile code, load user headers, or run an external configure script.
func (b executor) undefinedMacroProbe(ctx context.Context, dir, tool string, flags []string) func(string) bool {
	probe := sync.OnceValue(func() map[string]bool {
		for _, arg := range flags {
			if strings.HasPrefix(arg, "-include") || strings.HasPrefix(arg, "-imacros") || strings.HasPrefix(arg, "-fmodule") {
				return nil
			}
		}
		if b.scratch == nil || b.scratch.prepare() != nil {
			return nil
		}
		file, err := os.CreateTemp(b.stage, "predefined-*.c")
		if err != nil {
			return nil
		}
		defer os.Remove(file.Name())
		if file.Close() != nil {
			return nil
		}
		args := append(scanFlags(flags), "-E", "-dM", file.Name())
		var out bytes.Buffer
		if err := b.commandOutput(ctx, dir, tool, args, &out); err != nil {
			return nil
		}
		names := map[string]bool{}
		for line := range strings.SplitSeq(out.String(), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			def, ok := strings.CutPrefix(line, "#define ")
			if !ok {
				return nil
			}
			name, _, _ := strings.Cut(def, " ")
			name, _, _ = strings.Cut(name, "(")
			names[name] = true
		}
		if !names["__clang__"] {
			return nil
		}
		return names
	})
	return func(name string) bool { defined := probe(); return defined != nil && !defined[name] }
}

func (b executor) scanCompileInputs(ctx context.Context, dir, tool string, flags []string, source, dep string, preprocessedAssembly bool) error {
	var dates datePragmaAudit
	var assembler assemblyAudit
	var output io.Writer = &dates
	if preprocessedAssembly {
		source = filepath.ToSlash(source)
		output = io.MultiWriter(&dates, &assembler)
	}
	// -M suppresses warnings, including active date and time expansions.
	args := append(scanFlags(flags), "-E", "-MD", "-MF", dep, "-MT", "cpx-target", "-Wsystem-headers", "-Werror=date-time", source)
	if err := b.commandOutput(ctx, dir, tool, args, output); err != nil {
		if strings.Contains(err.Error(), "[-Werror,-Wdate-time]") {
			return actioncache.ErrTimeMacro
		}
		return err
	}
	dates.finishLine()
	if dates.suppressed {
		return fmt.Errorf("%w: compiler input disables the diagnostic", actioncache.ErrTimeMacro)
	}
	if preprocessedAssembly {
		if reason := assembler.reason(); reason != "" {
			return actioncache.UnverifiedInput(assemblyAuditReason + ": " + reason)
		}
	}
	return nil
}

// Clang can lower -Werror=date-time from source, including through an
// expanded _Pragma. Its preprocessed output prints the resulting pragma.
// Inspect directive prefixes while discarding the rest of the output.
type datePragmaAudit struct {
	line       [512]byte
	size       int
	suppressed bool
}

func (a *datePragmaAudit) Write(data []byte) (int, error) {
	size := len(data)
	for len(data) > 0 && !a.suppressed {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		a.size += copy(a.line[a.size:], line)
		if !complete {
			break
		}
		a.finishLine()
		data = rest
	}
	return size, nil
}

func (a *datePragmaAudit) finishLine() {
	if a.suppressed {
		return
	}
	line := bytes.TrimLeft(a.line[:a.size], " \t")
	a.size = 0
	if len(line) == 0 || line[0] != '#' {
		return
	}
	fields := strings.Fields(string(line[1:]))
	if len(fields) < 4 || fields[0] != "pragma" || (fields[1] != "clang" && fields[1] != "GCC") || fields[2] != "diagnostic" {
		return
	}
	if fields[3] != "ignored" && fields[3] != "warning" {
		return
	}
	// A truncated option cannot be used as evidence that the warning
	// remained enabled. Clang normally prints this as a short directive.
	a.suppressed = len(fields) < 5 || !strings.HasSuffix(fields[4], `"`) ||
		fields[4] == `"-Wdate-time"` || fields[4] == `"-Weverything"`
}
