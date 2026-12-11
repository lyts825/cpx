package build

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	maxAssemblyAudit    = 8 << 20
	assemblyAuditReason = "assembler dependencies are not covered by the C dependency file"
)

// rawAssemblyDigest binds the lexical proof to the bytes read by the action
// cache when it verifies the source. An unavailable proof leaves the ordinary
// compiler responsible for reporting syntax and I/O errors.
func rawAssemblyDigest(source string) (string, string) {
	file, err := os.Open(source)
	if err != nil {
		return "", "assembly source could not be audited"
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxAssemblyAudit+1))
	if err != nil {
		return "", "assembly source could not be audited"
	}
	if reason := auditAssembly(data, false); reason != "" {
		return "", reason
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), ""
}

// Keep preprocessing streaming even when a large source exceeds the proof
// budget. The compiler still writes the depfile and reports its diagnostics.
type assemblyAudit struct {
	data     []byte
	tooLarge bool
}

func (a *assemblyAudit) Write(data []byte) (int, error) {
	if !a.tooLarge && len(data) <= maxAssemblyAudit-len(a.data) {
		a.data = append(a.data, data...)
	} else {
		a.tooLarge = true
		a.data = nil
	}
	return len(data), nil
}

func (a *assemblyAudit) reason() string {
	if a.tooLarge {
		return "assembler output exceeds the audit size limit"
	}
	return auditAssembly(a.data, true)
}

// Audit the common integrated-assembler syntax used by the supported
// toolchains. Unknown directives and expansions are left to uncached assembly.
func auditAssembly(data []byte, preprocessed bool) string {
	if len(data) > maxAssemblyAudit {
		return "assembler input exceeds the audit size limit"
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "assembler input contains a NUL byte"
	}
	start := true
	for len(data) != 0 {
		c := data[0]
		switch {
		case c == ' ' || c == '\t':
			data = data[1:]
		case assemblyLineEnd(c) || c == ';':
			start = true
			data = data[1:]
		case c == '#' && start:
			end := assemblyEndOfLine(data)
			if !preprocessed {
				text := bytes.TrimLeft(data[1:end], " \t")
				if len(text) != 0 && text[0] >= '0' && text[0] <= '9' {
					return "source-supplied assembler line marker"
				}
			}
			data = data[end:]
		case bytes.HasPrefix(data, []byte("//")):
			data = data[assemblyEndOfLine(data):]
		case bytes.HasPrefix(data, []byte("/*")):
			end := bytes.Index(data[2:], []byte("*/"))
			if end < 0 {
				return "unterminated assembler comment"
			}
			data = data[end+4:]
		case c == '"':
			if start {
				return "quoted assembler label or instruction"
			}
			next := assemblyEndOfString(data)
			if next == 0 {
				return "ambiguous assembler string"
			}
			data = data[next:]
		case c == '\\' || c == '\'' || c < ' ' || c >= 127:
			return "assembler input uses an unproved token or expansion"
		case assemblyNameByte(c):
			end := 1
			for end < len(data) && assemblyNameByte(data[end]) {
				end++
			}
			word := string(data[:end])
			data = data[end:]
			if start {
				data = bytes.TrimLeft(data, " \t")
				if len(data) != 0 && data[0] == ':' {
					data = data[1:]
					continue
				}
			}
			if c == '.' {
				directive := strings.ToLower(word)
				if directive == ".include" || directive == ".incbin" || start && !safeAssemblyDirective(directive) {
					return "untracked assembler directive " + directive[:min(64, len(directive))]
				}
			}
			start = false
		default:
			if start {
				return "ambiguous start of assembler statement"
			}
			data = data[1:]
		}
	}
	return ""
}

func assemblyLineEnd(c byte) bool { return c == '\n' || c == '\r' }

func assemblyEndOfLine(data []byte) int {
	if end := bytes.IndexAny(data, "\r\n"); end >= 0 {
		return end
	}
	return len(data)
}

func assemblyEndOfString(data []byte) int {
	for i := 1; i < len(data); i++ {
		switch data[i] {
		case '"':
			return i + 1
		case '\\':
			i++
			if i == len(data) || assemblyLineEnd(data[i]) {
				return 0
			}
		case '\n', '\r', 0:
			return 0
		}
	}
	return 0
}

func assemblyNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '.' || c == '_' || c == '$'
}

func safeAssemblyDirective(name string) bool {
	switch name {
	case ".text", ".data", ".bss", ".section", ".subsection", ".pushsection", ".popsection", ".previous",
		".globl", ".global", ".local", ".extern", ".weak", ".weak_definition", ".weak_reference", ".private_extern",
		".hidden", ".protected", ".internal", ".type", ".size", ".symver", ".comm", ".lcomm", ".set", ".equ", ".equiv",
		".align", ".balign", ".p2align", ".ascii", ".asciz", ".string", ".byte", ".2byte", ".4byte", ".8byte",
		".short", ".hword", ".word", ".long", ".quad", ".zero", ".space", ".skip", ".fill", ".float", ".double",
		".uleb128", ".sleb128", ".att_syntax", ".intel_syntax", ".syntax", ".arch", ".cpu", ".inst",
		".def", ".scl", ".endef", ".cfi_startproc", ".cfi_endproc", ".cfi_def_cfa", ".cfi_def_cfa_offset",
		".cfi_def_cfa_register", ".cfi_adjust_cfa_offset", ".cfi_offset", ".cfi_restore", ".cfi_remember_state",
		".cfi_restore_state", ".seh_proc", ".seh_endproc", ".seh_endprologue", ".seh_pushreg",
		".seh_stackalloc", ".seh_setframe", ".seh_savereg", ".seh_savexmm":
		return true
	}
	return false
}
