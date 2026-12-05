package build

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// scanPreprocessedModule reads active tokens from the translation unit. Use
// the preprocessor's include-entry/exit markers to distinguish the main file
// from textual headers, while leaving #line within the main file effective.
func scanPreprocessedModule(input io.Reader) (moduleUnit, error) {
	reader := bufio.NewReader(input)
	var lexer moduleLexer
	var scan moduleStatements
	depth := 0
	discard := func(string) error { return nil }
	for {
		line, err := reader.ReadString('\n')
		if enter, leave, marker := moduleLineMarker(line); marker && lexer.rawEnd == "" && !lexer.comment {
			switch {
			case enter:
				depth++
			case leave && depth > 0:
				depth--
			}
		} else {
			emit := discard
			if depth == 0 {
				emit = scan.token
			}
			if parseErr := lexer.line(line, emit); parseErr != nil {
				return moduleUnit{}, parseErr
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return moduleUnit{}, err
		}
	}
	scan.unit.requires = unique(scan.unit.requires)
	return scan.unit, nil
}

func moduleLineMarker(line string) (enter, leave, marker bool) {
	line = strings.TrimSpace(line)
	value, directive := strings.CutPrefix(line, "#")
	if !directive {
		return false, false, false
	}
	value = strings.TrimSpace(value)
	fields := strings.Fields(value)
	if len(fields) < 2 {
		return false, false, false
	}
	if _, err := strconv.ParseUint(fields[0], 10, 64); err != nil {
		return false, false, false
	}
	value = strings.TrimSpace(value[len(fields[0]):])
	if value[0] != '"' {
		return false, false, false
	}
	pos := 1
	for pos < len(value) {
		switch value[pos] {
		case '"':
			for _, flag := range strings.Fields(value[pos+1:]) {
				enter = enter || flag == "1"
				leave = leave || flag == "2"
			}
			return enter, leave, true
		case '\\':
			pos++
		}
		pos++
	}
	return false, false, false
}

type moduleLexer struct {
	rawEnd  string
	comment bool
}

// Literal tokens are opaque, including raw strings spanning multiple lines.
// A single quote inside a preprocessing number is a C++ digit separator.
const moduleLiteral = "\x00literal"

func (l *moduleLexer) line(line string, emit func(string) error) error {
	for line != "" {
		if l.rawEnd != "" {
			at := strings.Index(line, l.rawEnd)
			if at < 0 {
				return nil
			}
			line, l.rawEnd = line[at+len(l.rawEnd):], ""
			continue
		}
		if l.comment {
			at := strings.Index(line, "*/")
			if at < 0 {
				return nil
			}
			line, l.comment = line[at+2:], false
			continue
		}
		line = strings.TrimLeftFunc(line, unicode.IsSpace)
		switch {
		case line == "", strings.HasPrefix(line, "//"), line[0] == '#':
			return nil
		case strings.HasPrefix(line, "/*"):
			line, l.comment = line[2:], true
			continue
		}
		if prefix, raw := moduleQuote(line); prefix != 0 {
			if err := emit(moduleLiteral); err != nil {
				return err
			}
			if raw {
				line = line[prefix:]
				delimiter, rest, ok := strings.Cut(line, "(")
				if !ok {
					return nil
				}
				line, l.rawEnd = rest, ")"+delimiter+"\""
			} else {
				line = moduleQuotedRest(line, prefix)
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(line)
		if moduleIdentStart(r) {
			for size < len(line) {
				next, width := utf8.DecodeRuneInString(line[size:])
				if !moduleIdentContinue(next) {
					break
				}
				size += width
			}
		} else if unicode.IsDigit(r) {
			for size < len(line) {
				next, width := utf8.DecodeRuneInString(line[size:])
				if !moduleIdentContinue(next) && next != '\'' && next != '.' {
					break
				}
				size += width
			}
		}
		if err := emit(line[:size]); err != nil {
			return err
		}
		line = line[size:]
	}
	return nil
}

func moduleQuote(line string) (prefix int, raw bool) {
	for _, start := range []string{`R"`, `u8R"`, `uR"`, `UR"`, `LR"`} {
		if strings.HasPrefix(line, start) {
			return len(start), true
		}
	}
	for _, start := range []string{`"`, `u8"`, `u"`, `U"`, `L"`, `'`, `u8'`, `u'`, `U'`, `L'`} {
		if strings.HasPrefix(line, start) {
			return len(start), false
		}
	}
	return 0, false
}

func moduleQuotedRest(line string, prefix int) string {
	quote := line[prefix-1]
	for pos := prefix; pos < len(line); pos++ {
		if line[pos] == quote {
			return line[pos+1:]
		}
		if line[pos] == '\\' {
			pos++
		}
	}
	return ""
}

type moduleStatements struct {
	unit     moduleUnit
	member   string
	depth    int
	ordinary bool
	tokens   []string
}

func (s *moduleStatements) token(token string) error {
	// Clang 23 emits reserved tokens to preserve contextual module keywords
	// when its preprocessed output is compiled again. Older Clang and Zig
	// emit ordinary module/import tokens.
	switch token {
	case "__preprocessed_module":
		token = "module"
	case "__preprocessed_import":
		token = "import"
	}
	switch token {
	case "{":
		s.depth++
		s.tokens = s.tokens[:0]
	case "}":
		if s.depth > 0 {
			s.depth--
		}
		s.ordinary = false
	case ";":
		if s.depth == 0 {
			err := s.statement()
			s.tokens = s.tokens[:0]
			s.ordinary = false
			return err
		}
	default:
		if s.depth != 0 || s.ordinary {
			return nil
		}
		if len(s.tokens) == 0 && token != "module" && token != "import" && token != "export" {
			s.ordinary = true
			return nil
		}
		s.tokens = append(s.tokens, token)
	}
	return nil
}

func (s *moduleStatements) statement() error {
	tokens := s.tokens
	exported := len(tokens) != 0 && tokens[0] == "export"
	if exported {
		tokens = tokens[1:]
	}
	if len(tokens) < 2 {
		return nil
	}
	for i := 1; i < len(tokens)-1; i++ {
		if tokens[i] == "[" && tokens[i+1] == "[" {
			tokens = tokens[:i]
			break
		}
	}
	directive := tokens[0]
	if directive != "module" && directive != "import" || len(tokens) < 2 {
		return nil
	}
	if directive == "import" && (tokens[1] == "<" || tokens[1] == moduleLiteral) {
		return fmt.Errorf("MODULE_UNSUPPORTED: header-unit imports are unsupported")
	}
	name, relative := moduleNameTokens(tokens[1:])
	if name == "" {
		return nil
	}
	if directive == "import" {
		if relative {
			primary, _, _ := strings.Cut(s.member, ":")
			if primary == "" {
				return fmt.Errorf("relative module partition :%s requires a containing module", name)
			}
			name = primary + ":" + name
		}
		s.unit.requires = append(s.unit.requires, name)
		return nil
	}
	// module :private marks a fragment of the current interface. It is
	// distinct from a named partition, which has an explicit primary name.
	if relative {
		return nil
	}
	if s.member != "" {
		return fmt.Errorf("multiple named module declarations %q and %q", s.member, name)
	}
	s.member = name
	if exported || strings.Contains(name, ":") {
		s.unit.provides, s.unit.exported = name, exported
	} else {
		// A non-partition implementation implicitly imports its primary
		// interface even when the source has no explicit import declaration.
		s.unit.requires = append(s.unit.requires, name)
	}
	return nil
}

func moduleNameTokens(tokens []string) (name string, relative bool) {
	if len(tokens) == 0 {
		return "", false
	}
	if tokens[0] == ":" {
		relative, tokens = true, tokens[1:]
	}
	partition := relative
	for i, token := range tokens {
		if i%2 == 0 {
			if !validModuleIdentifier(token) {
				return "", false
			}
			continue
		}
		if token == ":" && !partition {
			partition = true
		} else if token != "." {
			return "", false
		}
	}
	if len(tokens)%2 == 0 {
		return "", false
	}
	return strings.Join(tokens, ""), relative
}

func validModuleName(name string) bool {
	primary, partition, qualified := strings.Cut(name, ":")
	valid := func(value string) bool {
		for _, component := range strings.Split(value, ".") {
			if !validModuleIdentifier(component) {
				return false
			}
		}
		return true
	}
	return valid(primary) && (!qualified || valid(partition))
}

func validModuleIdentifier(value string) bool {
	first, size := utf8.DecodeRuneInString(value)
	if !moduleIdentStart(first) {
		return false
	}
	for _, next := range value[size:] {
		if !moduleIdentContinue(next) {
			return false
		}
	}
	return true
}

func moduleIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

func moduleIdentContinue(r rune) bool {
	return moduleIdentStart(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}
