// Package cmakeproject reads the CMake language supported by cpx and converts
// the resulting project to native build graphs.
package cmakeproject

import (
	"fmt"
	"strings"
)

type argument struct {
	text string
	kind byte // 0: unquoted, '"': quoted, '[': bracket
}

type command struct {
	file string
	line int
	name string
	args []argument
}

func (c command) invalid(format string, args ...any) error {
	return fmt.Errorf("CMAKE_INVALID: %s:%d: %s: %s", c.file, c.line, c.name, fmt.Sprintf(format, args...))
}

func (c command) unsupported(format string, args ...any) error {
	return fmt.Errorf("CMAKE_UNSUPPORTED: %s:%d: %s: %s", c.file, c.line, c.name, fmt.Sprintf(format, args...))
}

type lexer struct {
	file, input string
	line, pos   int
}

func parse(file, input string) ([]command, error) {
	l := lexer{file: file, input: strings.TrimPrefix(input, "\ufeff"), line: 1}
	var result []command
	for {
		if err := l.space(); err != nil {
			return nil, err
		}
		if l.pos == len(l.input) {
			return result, nil
		}
		line, start := l.line, l.pos
		for identifierByte(l.peek(), l.pos == start) {
			l.take()
		}
		if start == l.pos {
			return nil, l.invalid("预期命令名")
		}
		c := command{file: file, line: line, name: strings.ToLower(l.input[start:l.pos])}
		if err := l.space(); err != nil {
			return nil, err
		}
		if l.peek() != '(' {
			return nil, c.invalid("预期左括号")
		}
		l.take()
		depth := 1
		for depth != 0 {
			if err := l.space(); err != nil {
				return nil, err
			}
			if l.pos == len(l.input) {
				return nil, c.invalid("缺少右括号")
			}
			switch b := l.peek(); b {
			case '(':
				depth++
				c.args = append(c.args, argument{text: string(l.take())})
			case ')':
				depth--
				l.take()
				if depth != 0 {
					c.args = append(c.args, argument{text: ")"})
				}
			default:
				arg, err := l.argument()
				if err != nil {
					return nil, err
				}
				c.args = append(c.args, arg)
			}
		}
		result = append(result, c)
	}
}

func identifierByte(b byte, first bool) bool {
	return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || !first && b >= '0' && b <= '9'
}

func (l *lexer) invalid(message string) error {
	return fmt.Errorf("CMAKE_INVALID: %s:%d: %s", l.file, l.line, message)
}

func (l *lexer) peek() byte {
	if l.pos == len(l.input) {
		return 0
	}
	return l.input[l.pos]
}

func (l *lexer) take() byte {
	b := l.input[l.pos]
	l.pos++
	if b == '\n' {
		l.line++
	}
	return b
}

func (l *lexer) space() error {
	for l.pos < len(l.input) {
		switch l.peek() {
		case ' ', '\t', '\r', '\n':
			l.take()
		case '#':
			l.take()
			if end, ok := l.bracketEnd(); ok {
				if _, err := l.bracket(end); err != nil {
					return err
				}
			} else {
				for l.pos < len(l.input) && l.take() != '\n' {
				}
			}
		default:
			return nil
		}
	}
	return nil
}

func (l *lexer) bracketEnd() (string, bool) {
	if l.peek() != '[' {
		return "", false
	}
	i := l.pos + 1
	for i < len(l.input) && l.input[i] == '=' {
		i++
	}
	if i == len(l.input) || l.input[i] != '[' {
		return "", false
	}
	end := "]" + l.input[l.pos+1:i] + "]"
	l.pos = i + 1
	return end, true
}

func (l *lexer) bracket(end string) (string, error) {
	start := l.pos
	offset := strings.Index(l.input[start:], end)
	if offset < 0 {
		return "", l.invalid("未结束的括号参数或注释")
	}
	text := l.input[start : start+offset]
	l.line += strings.Count(text, "\n")
	l.pos += offset + len(end)
	return strings.TrimPrefix(strings.TrimPrefix(text, "\r\n"), "\n"), nil
}

// Escape markers preserve a literal semicolon or dollar through expansion.
const escapedSemicolon = '\x01'
const escapedDollar = '\x02'

func (l *lexer) argument() (argument, error) {
	if end, ok := l.bracketEnd(); ok {
		value, err := l.bracket(end)
		return argument{value, '['}, err
	}
	var result argument
	if l.peek() == '"' {
		result.kind = l.take()
	}
	var value strings.Builder
	for l.pos < len(l.input) {
		b := l.peek()
		if result.kind == '"' && b == '"' {
			l.take()
			result.text = value.String()
			return result, nil
		}
		if result.kind == 0 && strings.ContainsRune(" \t\r\n()#", rune(b)) {
			break
		}
		l.take()
		if b != '\\' {
			if b == '"' || b < ' ' && b != '\t' && b != '\r' && b != '\n' {
				return argument{}, l.invalid("无法读取参数，请使用独立的引号或括号参数")
			}
			value.WriteByte(b)
			continue
		}
		if l.pos == len(l.input) {
			return argument{}, l.invalid("不完整的转义")
		}
		switch b := l.take(); b {
		case '\r':
			if l.peek() != '\n' {
				return argument{}, l.invalid("无效换行转义")
			}
			l.take()
		case '\n':
		case 'n':
			value.WriteByte('\n')
		case 'r':
			value.WriteByte('\r')
		case 't':
			value.WriteByte('\t')
		case ';':
			value.WriteByte(escapedSemicolon)
		case '$':
			value.WriteByte(escapedDollar)
		default:
			if identifierByte(b, false) {
				return argument{}, l.invalid("无效转义 \\" + string(b))
			}
			value.WriteByte(b)
		}
	}
	if result.kind == '"' {
		return argument{}, l.invalid("未结束的引号参数")
	}
	result.text = value.String()
	return result, nil
}
