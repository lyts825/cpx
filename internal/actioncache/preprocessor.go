package actioncache

import (
	"sort"
	"strings"
)

type ppToken struct {
	text       string
	space      bool
	unresolved bool
}

type ppMacro struct {
	name     string
	params   []string
	body     []ppToken
	function bool
	opaque   bool
}

type ppInclude struct {
	operand []ppToken
	guards  [][]ppToken
	next    bool
}

type ppSource struct {
	macros      []ppMacro
	includes    []ppInclude
	conditions  [][]ppToken
	volatile    bool
	unsupported bool
}

// Analyze only tokens relevant to the dependency proof. The compiler decides
// which branches and includes actually run and writes their reads to a depfile.
func scanPreprocessor(data string) ppSource {
	data = strings.TrimPrefix(data, "\ufeff")
	source := scanPreprocessorTokens(data, false)
	if strings.Contains(data, "??") {
		// Trigraph handling depends on the language mode. Both forms must have
		// safe lookups if the action is to be restored without preprocessing.
		old := scanPreprocessorTokens(data, true)
		source.macros = append(source.macros, old.macros...)
		source.includes = append(source.includes, old.includes...)
		source.conditions = append(source.conditions, old.conditions...)
		source.volatile = source.volatile || old.volatile
		source.unsupported = source.unsupported || old.unsupported
	}
	return source
}

func scanPreprocessorTokens(data string, trigraphs bool) ppSource {
	lexer := newPPLexer(data, trigraphs)
	var source ppSource
	var line []ppToken
	var guards [][]ppToken
	atStart, directive := true, false
	for {
		token := lexer.next()
		switch token.text {
		case "", "\n":
			if directive {
				guards = source.directive(line, guards)
			}
			line = nil
			atStart, directive = true, false
		default:
			if atStart {
				directive = token.text == "#" || token.text == "%:"
				atStart = false
				if directive {
					continue
				}
			}
			if directive {
				line = append(line, token)
			}
			if timeMacro(token.text) {
				source.volatile = true
			}
		}
		if token.text == "" {
			break
		}
	}
	source.unsupported = lexer.invalid
	return source
}

func (s *ppSource) directive(tokens []ppToken, guards [][]ppToken) [][]ppToken {
	if len(tokens) == 0 {
		return guards
	}
	switch tokens[0].text {
	case "include", "include_next", "import", "embed":
		s.includes = append(s.includes, ppInclude{operand: tokens[1:], guards: append([][]ppToken(nil), guards...), next: tokens[0].text == "include_next"})
	case "if":
		s.conditions = append(s.conditions, tokens[1:])
		guards = append(guards, tokens[1:])
	case "ifdef":
		guards = append(guards, tokens)
	case "ifndef":
		guards = append(guards, nil)
	case "elif", "elifdef", "elifndef", "else":
		if len(guards) == 0 {
			break
		}
		guards[len(guards)-1] = nil
		if tokens[0].text == "elif" {
			s.conditions = append(s.conditions, tokens[1:])
			guards[len(guards)-1] = tokens[1:]
		}
	case "endif":
		if len(guards) > 0 {
			guards = guards[:len(guards)-1]
		}
	case "define":
		if m, ok := readPPMacro(tokens[1:]); ok {
			s.macros = append(s.macros, m)
		}
	}
	return guards
}

func timeMacro(s string) bool {
	return s == "__DATE__" || s == "__TIME__" || s == "__TIMESTAMP__"
}

func readPPMacro(tokens []ppToken) (ppMacro, bool) {
	if len(tokens) == 0 || !ppName(tokens[0].text) {
		return ppMacro{}, false
	}
	m := ppMacro{name: tokens[0].text, body: tokens[1:]}
	if len(m.body) == 0 || m.body[0].text != "(" || m.body[0].space {
		return m, true
	}
	params, end, ok := ppArguments(m.body)
	m.function = true
	m.opaque = !ok
	if ok {
		m.body = m.body[end:]
		for _, param := range params {
			if len(param) != 1 || !ppName(param[0].text) {
				m.opaque = true
				continue
			}
			m.params = append(m.params, param[0].text)
		}
	}
	return m, true
}

// ppArguments splits a balanced parenthesized argument list and returns the
// position immediately after the close parenthesis.
func ppArguments(tokens []ppToken) ([][]ppToken, int, bool) {
	if len(tokens) == 0 || tokens[0].text != "(" {
		return nil, 0, false
	}
	var args [][]ppToken
	start, depth := 1, 0
	for i, token := range tokens[1:] {
		i++
		switch token.text {
		case "(":
			depth++
		case ")":
			if depth == 0 {
				if i != start || len(args) != 0 {
					args = append(args, tokens[start:i])
				}
				return args, i + 1, true
			}
			depth--
		case ",":
			if depth == 0 {
				args = append(args, tokens[start:i])
				start = i + 1
			}
		}
	}
	return nil, 0, false
}

type ppLexer struct {
	source, text string
	positions    []ppPosition
	pos          int
	invalid      bool
}

// Translation removes line splices and changes trigraph lengths. Record
// offset changes rather than a source position for every ordinary byte.
type ppPosition struct{ text, source int }

func newPPLexer(data string, trigraphs bool) ppLexer {
	lexer := ppLexer{source: data, text: data}
	if !trigraphs && !hasPPSplice(data) {
		return lexer
	}
	var text strings.Builder
	text.Grow(len(data))
	delta := 0
	for i := 0; i < len(data); {
		start := i
		c := data[i]
		i++
		if trigraphs && c == '?' && i+1 < len(data) && data[i] == '?' {
			if j := strings.IndexByte("=/'()!<>-", data[i+1]); j >= 0 {
				c = "#\\^[]|{}~"[j]
				i += 2
			}
		}
		if c == '\\' {
			if end := ppSpliceEnd(data, i); end != 0 {
				i = end
				continue
			}
		}
		if offset := start - text.Len(); offset != delta {
			lexer.positions = append(lexer.positions, ppPosition{text.Len(), start})
			delta = offset
		}
		text.WriteByte(c)
	}
	lexer.text = text.String()
	return lexer
}

func hasPPSplice(data string) bool {
	for {
		_, rest, found := strings.Cut(data, "\\")
		if !found {
			return false
		}
		if ppSpliceEnd(rest, 0) != 0 {
			return true
		}
		data = rest
	}
}

func ppSpliceEnd(data string, start int) int {
	for start < len(data) {
		switch data[start] {
		case ' ', '\t', '\r':
			start++
		case '\n':
			return start + 1
		default:
			return 0
		}
	}
	return 0
}

func (l *ppLexer) next() ppToken {
	space := false
	for l.pos < len(l.text) {
		start := l.pos
		rest := l.text[start:]
		c := rest[0]
		l.pos++
		switch {
		case c == ' ' || c == '\t' || c == '\v' || c == '\f' || c == '\r':
			space = true
			continue
		case strings.HasPrefix(rest, "//"):
			l.pos = len(l.text)
			if end := strings.IndexByte(rest, '\n'); end >= 0 {
				l.pos = start + end
			}
			continue
		case strings.HasPrefix(rest, "/*"):
			space = true
			if end := strings.Index(rest[2:], "*/"); end >= 0 {
				l.pos = start + end + 4
				continue
			}
			l.invalid, l.pos = true, len(l.text)
			continue
		case c == '"' || c == '\'':
			l.readQuote(c)
		case '0' <= c && c <= '9' || c == '.' && len(rest) > 1 && '0' <= rest[1] && rest[1] <= '9':
			l.readNumber()
		case isPPWord(c):
			for l.pos < len(l.text) && isPPWord(l.text[l.pos]) {
				l.pos++
			}
			word := l.text[start:l.pos]
			if l.pos < len(l.text) && l.text[l.pos] == '"' && rawPrefix(word) {
				l.readRawQuote()
			}
		case strings.HasPrefix(rest, "%:%:"):
			l.pos += 3
			return ppToken{text: "##", space: space}
		case strings.HasPrefix(rest, "##") || strings.HasPrefix(rest, "%:"):
			l.pos++
		}
		return ppToken{text: l.text[start:l.pos], space: space}
	}
	return ppToken{}
}

func (l *ppLexer) readQuote(quote byte) {
	for l.pos < len(l.text) {
		c := l.text[l.pos]
		l.pos++
		if c == quote {
			return
		}
		if c == '\\' && l.pos < len(l.text) {
			l.pos++
		} else if c == '\n' {
			l.pos--
			break
		}
	}
	// The compiler remains responsible for diagnosing malformed literals.
}

func (l *ppLexer) readNumber() {
	for l.pos < len(l.text) {
		c := l.text[l.pos]
		previous := l.text[l.pos-1]
		if !isPPWord(c) && c != '.' &&
			!(c == '\'' && l.pos+1 < len(l.text) && isPPWord(l.text[l.pos+1])) &&
			!((c == '+' || c == '-') && strings.ContainsRune("EePp", rune(previous))) {
			return
		}
		l.pos++
	}
}

func rawPrefix(word string) bool {
	return word == "R" || word == "u8R" || word == "uR" || word == "UR" || word == "LR"
}

func (l *ppLexer) readRawQuote() {
	start := l.sourcePosition(l.pos) + 1
	rest := l.source[start:]
	open := strings.IndexByte(rest, '(')
	if open < 0 || open > 16 || strings.ContainsAny(rest[:open], " \\)\t\r\n\v\f") {
		l.invalid, l.pos = true, len(l.text)
		return
	}
	closing := ")" + rest[:open] + "\""
	end := strings.Index(rest[open+1:], closing)
	if end < 0 {
		l.invalid, l.pos = true, len(l.text)
		return
	}
	end += start + open + 1 + len(closing)
	l.pos = l.textPosition(end)
}

func (l *ppLexer) sourcePosition(pos int) int {
	i := sort.Search(len(l.positions), func(i int) bool { return l.positions[i].text > pos })
	if i > 0 {
		previous := l.positions[i-1]
		pos += previous.source - previous.text
	}
	return pos
}

func (l *ppLexer) textPosition(pos int) int {
	i := sort.Search(len(l.positions), func(i int) bool { return l.positions[i].source >= pos })
	if i > 0 {
		previous := l.positions[i-1]
		pos -= previous.source - previous.text
	}
	if i < len(l.positions) {
		pos = min(pos, l.positions[i].text)
	}
	return min(pos, len(l.text))
}

func isPPWord(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '$' || c >= 128
}

func ppName(s string) bool {
	if s == "" || '0' <= s[0] && s[0] <= '9' {
		return false
	}
	for i := range len(s) {
		if !isPPWord(s[i]) {
			return false
		}
	}
	return true
}
