package build

import (
	"bytes"
	"strings"
)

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
