package actioncache

import (
	"slices"
	"strings"
)

const (
	maxPPMacroVariants = 32
	maxPPMacroTokens   = 4096
)

// Values checked against the supported Clang target triples. A nil entry is
// a spelling recognized by stdint.h but never predefined for these targets.
// Source and command-line overrides are still enumerated independently.
var ppIntegerBuiltins = map[string][]ppMacro{
	"__WCHAR_WIDTH__":      ppBuiltinValues("16", "32"),
	"__WINT_WIDTH__":       ppBuiltinValues("16", "32"),
	"__SIG_ATOMIC_WIDTH__": ppBuiltinValues("32"),
	"__INT8_C_SUFFIX__":    ppBuiltinValues(""),
	"__INT16_C_SUFFIX__":   ppBuiltinValues(""),
	"__INT24_C_SUFFIX__":   nil,
	"__INT32_C_SUFFIX__":   ppBuiltinValues(""),
	"__INT40_C_SUFFIX__":   nil,
	"__INT48_C_SUFFIX__":   nil,
	"__INT56_C_SUFFIX__":   nil,
	"__INT64_C_SUFFIX__":   ppBuiltinValues("L", "LL"),
	"__INTMAX_C_SUFFIX__":  ppBuiltinValues("L", "LL"),
	"__UINT8_C_SUFFIX__":   ppBuiltinValues(""),
	"__UINT16_C_SUFFIX__":  ppBuiltinValues(""),
	"__UINT24_C_SUFFIX__":  nil,
	"__UINT32_C_SUFFIX__":  ppBuiltinValues("U"),
	"__UINT40_C_SUFFIX__":  nil,
	"__UINT48_C_SUFFIX__":  nil,
	"__UINT56_C_SUFFIX__":  nil,
	"__UINT64_C_SUFFIX__":  ppBuiltinValues("UL", "ULL"),
	"__UINTMAX_C_SUFFIX__": ppBuiltinValues("UL", "ULL"),
}

func ppBuiltinValues(values ...string) []ppMacro {
	defs := make([]ppMacro, len(values))
	for i, value := range values {
		if value != "" {
			defs[i].body = []ppToken{{text: value}}
		}
	}
	return defs
}

func (p ppProof) expandPPMacro(m ppMacro, tail []ppToken, depth int) (bodies [][]ppToken, remaining []ppToken, applies, valid bool) {
	var args [][]ppToken
	remaining = tail
	if m.function {
		if len(tail) == 0 || tail[0].text != "(" {
			return nil, nil, false, false
		}
		parsed, end, ok := ppArguments(tail)
		// A variadic fallback such as #define HAS(...) 0 ignores its
		// arguments. Other definitions of HAS are still checked separately.
		if ok && m.opaque && len(m.body) == 1 && (m.body[0].text == "0" || m.body[0].text == "1") {
			return [][]ppToken{m.body}, tail[end:], true, true
		}
		if ok && len(parsed) == 0 && len(m.params) == 1 {
			parsed = [][]ppToken{nil}
		}
		if !ok || len(parsed) != len(m.params) {
			return nil, nil, true, false
		}
		args, remaining = parsed, tail[end:]
	}
	if m.opaque || depth >= maxPPExpansionDepth || len(m.body) > maxPPMacroTokens {
		return nil, nil, true, false
	}
	for _, arg := range args {
		if slices.ContainsFunc(arg, func(token ppToken) bool { return token.text == "##" }) {
			return nil, nil, true, false
		}
	}
	if !m.function && !slices.ContainsFunc(m.body, func(token ppToken) bool {
		return token.text == "#" || token.text == "%:" || token.text == "##"
	}) {
		return [][]ppToken{m.body}, remaining, true, true
	}

	// The # operator quotes the original tokens. Only a single, resolved
	// identifier has an unambiguous spelling without escaping or whitespace.
	// An outer forwarding macro already enumerates its argument variants.
	// verifyHeader still has to prove the resulting lookup is tracked.
	if m.function && len(m.params) == 1 && len(m.body) == 2 && m.body[0].text == "#" &&
		m.body[1].text == m.params[0] && len(args[0]) == 1 {
		t := args[0][0]
		if !t.unresolved && ppName(t.text) && !ppPredefinedName(t.text) && !isPPBuiltin(t.text) && len(t.text) <= maxHeaderSpellingBytes {
			return [][]ppToken{{{text: "\"" + t.text + "\""}}}, remaining, true, true
		}
	}

	// Parameters beside ## use their original tokens. Elsewhere C expands the
	// argument before substituting it, which matters when a wrapper forwards
	// the result to a second macro that performs the paste.
	preexpanded := make([][][]ppToken, len(args))
	bodies = [][]ppToken{nil}
	for i, token := range m.body {
		if token.text == "#" || token.text == "%:" {
			return nil, nil, true, false
		}
		index := slices.Index(m.params, token.text)
		choices := [][]ppToken{{token}}
		if index >= 0 {
			pasted := i > 0 && m.body[i-1].text == "##" || i+1 < len(m.body) && m.body[i+1].text == "##"
			if pasted {
				choices = [][]ppToken{args[index]}
				if len(args[index]) == 0 {
					// A placemarker contributes no spelling to its pasted token.
					choices = [][]ppToken{{{}}}
				}
			} else {
				if preexpanded[index] == nil {
					var ok bool
					preexpanded[index], ok = p.ppArgumentVariants(args[index], depth+1)
					if !ok {
						return nil, nil, true, false
					}
				}
				choices = preexpanded[index]
			}
		}
		if len(bodies)*len(choices) > maxPPMacroVariants {
			return nil, nil, true, false
		}
		if len(choices) == 1 {
			choice := choices[0]
			for j, body := range bodies {
				if !p.reserve(len(body) + len(choice)) {
					return nil, nil, true, false
				}
				next := append(body, choice...)
				if index >= 0 && len(choice) != 0 {
					next[len(body)].space = token.space
				}
				bodies[j] = next
			}
			continue
		}
		next := make([][]ppToken, 0, len(bodies)*len(choices))
		for _, prefix := range bodies {
			for _, choice := range choices {
				if !p.reserve(len(prefix) + len(choice)) {
					return nil, nil, true, false
				}
				body := append(slices.Clone(prefix), choice...)
				if index >= 0 && len(choice) != 0 {
					body[len(prefix)].space = token.space
				}
				next = append(next, body)
			}
		}
		bodies = next
	}
	for i, body := range bodies {
		var ok bool
		bodies[i], ok = ppPasteTokens(body)
		if !ok {
			return nil, nil, true, false
		}
	}
	return bodies, remaining, true, true
}

// Definitions are collected from compiler-read files without guessing which
// definition was in scope. Prove each bounded expansion, including the raw
// argument because a collected definition could have been inactive.
func (p ppProof) ppArgumentVariants(tokens []ppToken, depth int) ([][]ppToken, bool) {
	if len(tokens) > maxPPMacroTokens || slices.ContainsFunc(tokens, func(t ppToken) bool { return t.text == "##" }) {
		return nil, false
	}
	if !p.reserve(len(tokens)) {
		return nil, false
	}
	initial := slices.Clone(tokens)
	p.markUnresolved(initial)
	variants := [][]ppToken{initial}
	for i := 0; i < len(variants); i++ {
		variant := variants[i]
		for j, token := range variant {
			defs := p.macros[token.text]
			if builtin := ppIntegerBuiltins[token.text]; len(builtin) > 0 {
				defs = slices.Concat(defs, builtin)
			}
			for _, m := range defs {
				if !p.reserve(len(m.body)) {
					return nil, false
				}
				bodies, tail, applies, valid := p.expandPPMacro(m, variant[j+1:], depth)
				if !applies {
					continue
				}
				if !valid {
					return nil, false
				}
				for _, body := range bodies {
					if !p.reserve(j + len(body) + len(tail)) {
						return nil, false
					}
					expanded := append(slices.Clone(variant[:j]), body...)
					if len(body) != 0 {
						expanded[j].space = token.space
					}
					expanded = append(expanded, tail...)
					p.markUnresolved(expanded)
					if slices.ContainsFunc(variants, func(other []ppToken) bool { return slices.Equal(expanded, other) }) {
						continue
					}
					if len(variants) >= maxPPMacroVariants {
						return nil, false
					}
					variants = append(variants, expanded)
				}
			}
		}
	}
	return variants, true
}

func (p ppProof) markUnresolved(tokens []ppToken) {
	for i := range tokens {
		name := tokens[i].text
		_, knownIntegerBuiltin := ppIntegerBuiltins[name]
		if !ppName(name) || probeName(name) || len(p.macros[name]) != 0 || knownIntegerBuiltin {
			continue
		}
		// Driver-defined identifiers are absent from the compiler-read files.
		// Preserve them as unknown instead of assuming a forwarded paste sees
		// the unexpanded identifier. Ordinary arguments remain untouched.
		tokens[i].unresolved = ppPredefinedName(name)
	}
}

func ppPredefinedName(name string) bool {
	if strings.HasPrefix(name, "__") || strings.HasPrefix(name, "TARGET_OS_") || strings.HasPrefix(name, "_M_") ||
		strings.HasPrefix(name, "_MSC_") {
		return true
	}
	switch name {
	case "linux", "unix", "i386", "amd64", "WIN32", "WIN64", "WINNT", "_WIN32", "_WIN64",
		"_GNU_SOURCE", "_LP64", "_ILP32", "_REENTRANT", "_OPENMP", "_MSVC_LANG", "_CPPRTTI", "_CPPUNWIND",
		"_cdecl", "_fastcall", "_pascal", "_stdcall", "_thiscall":
		return true
	}
	return false
}

func ppPasteTokens(body []ppToken) ([]ppToken, bool) {
	result := body[:0]
	for i := 0; i < len(body); i++ {
		if body[i].text != "##" {
			result = append(result, body[i])
			continue
		}
		if len(result) == 0 || i+1 == len(body) || body[i+1].text == "##" {
			return nil, false
		}
		left := &result[len(result)-1]
		if left.unresolved || body[i+1].unresolved {
			return nil, false
		}
		left.text += body[i+1].text
		if left.text != "" && !ppPasteWord(left.text) {
			return nil, false
		}
		i++
	}
	return slices.DeleteFunc(result, func(token ppToken) bool { return token.text == "" }), true
}

// A paste must form one identifier or preprocessing number. Punctuation,
// literals, and composite spellings are outside the dependency proof.
func ppPasteWord(text string) bool {
	if ppName(text) {
		return true
	}
	if text == "" || (text[0] < '0' || text[0] > '9') && text[0] != '.' {
		return false
	}
	lexer := newPPLexer(text, false)
	return text != "." && lexer.next().text == text && lexer.next().text == ""
}
