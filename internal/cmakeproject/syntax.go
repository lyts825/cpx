// Package cmakeproject 在进程内解析 cpx 支持的 CMake 语法子集，
// 将本地项目转换为原生构建图。
package cmakeproject

import (
	"fmt"
	"strings"
)

// argument 保留参数文本及引用方式，
// 因为变量展开、列表分隔和条件关键字识别都依赖原始引用语法。
type argument struct {
	text string
	kind byte // 零值表示无引号，双引号和左方括号分别标识对应的引用方式。
}

// command 保存命令来源与尚未展开的参数，只有执行到所在分支时才根据当时的作用域展开。
type command struct {
	file string
	line int
	name string
	args []argument
}

// invalid 为缺少配对符号或参数不合法等项目错误附上文件、行号和命令名。
func (c command) invalid(format string, args ...any) error {
	return fmt.Errorf("CMAKE_INVALID: %s:%d: %s: %s", c.file, c.line, c.name, fmt.Sprintf(format, args...))
}

// unsupported 标识超出当前解释器支持范围的用法，并给出在项目文件中的具体位置。
func (c command) unsupported(format string, args ...any) error {
	return fmt.Errorf("CMAKE_UNSUPPORTED: %s:%d: %s: %s", c.file, c.line, c.name, fmt.Sprintf(format, args...))
}

// lexer 逐字节扫描单个列表文件，同时维护行号以定位跨行参数或注释中的语法错误。
type lexer struct {
	file, input string
	line, pos   int
}

// parse 跳过文件头和注释，按不区分大小写的命令名收集参数，保留条件表达式内部的括号。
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
		// 最外层括号限定命令边界，嵌套括号作为独立参数留给条件解析器。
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

// identifierByte 规定命令名与变量名可用的 ASCII 字符，数字只能出现在首字符之后。
func identifierByte(b byte, first bool) bool {
	return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || !first && b >= '0' && b <= '9'
}

// invalid 在尚未构造完整命令时按扫描器当前行号报告语法问题。
func (l *lexer) invalid(message string) error {
	return fmt.Errorf("CMAKE_INVALID: %s:%d: %s", l.file, l.line, message)
}

// peek 查看下一字节而不推进位置，输入结束时以零值表示无可读字节。
func (l *lexer) peek() byte {
	if l.pos == len(l.input) {
		return 0
	}
	return l.input[l.pos]
}

// take 消费调用方已经确认存在的字节，遇到换行同步推进诊断行号。
func (l *lexer) take() byte {
	b := l.input[l.pos]
	l.pos++
	if b == '\n' {
		l.line++
	}
	return b
}

// space 连续跳过空白、行注释和带配对分隔符的括号注释，未闭合的注释立即报错。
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

// bracketEnd 识别由方括号与若干等号构成的起始标记。
// 只有完整匹配时才推进并返回对应的结束标记。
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

// bracket 原样读取到匹配的结束标记，计入正文占用的行数并去掉紧随起始标记的换行。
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

// escapedSemicolon 暂存被转义的分号，使其在变量展开后不会被当作列表分隔符。
const escapedSemicolon = '\x01'

// escapedDollar 暂存被转义的美元符号，避免后续把字面量识别为变量引用。
const escapedDollar = '\x02'

// argument 解析括号、双引号和无引号参数。括号内容直接保留，
// 其他形式先处理转义与续行再交给展开阶段。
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
