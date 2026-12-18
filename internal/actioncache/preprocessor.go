package actioncache

import (
	"sort"
	"strings"
)

// ppToken 保存预处理记号和前导空白。空白会影响函数式宏识别和头文件拼写，
// unresolved 标记可能还会由编译器替换的名称。
type ppToken struct {
	text       string
	space      bool
	unresolved bool
}

// ppMacro 保留一个可能生效的宏定义。无法可靠拆分参数时标为 opaque，
// 只有不依赖参数内容的特例可以继续分析。
type ppMacro struct {
	name     string
	params   []string
	body     []ppToken
	function bool
	opaque   bool
}

// ppInclude 记录一次文件查找的原始操作数、所在分支的条件栈和是否使用 include_next。
type ppInclude struct {
	operand []ppToken
	guards  [][]ppToken
	next    bool
}

// ppSource 汇总一个文件中可能影响依赖选择和可复现性的词法信息，供不同编译环境分别验证。
type ppSource struct {
	macros      []ppMacro
	includes    []ppInclude
	conditions  [][]ppToken
	volatile    bool
	unsupported bool
}

// scanPreprocessor 只分析依赖验证需要的预处理记号。
// 实际启用了哪些分支和头文件仍由编译器决定，
// 并通过依赖文件记录。扫描器额外检查可能改变查找结果的拼写。
func scanPreprocessor(data string) ppSource {
	data = strings.TrimPrefix(data, "\ufeff")
	source := scanPreprocessorTokens(data, false)
	if strings.Contains(data, "??") {
		// 三字符组是否生效取决于语言模式。若要跳过预处理并恢复缓存，两种解释下的查找都必须可跟踪。
		old := scanPreprocessorTokens(data, true)
		source.macros = append(source.macros, old.macros...)
		source.includes = append(source.includes, old.includes...)
		source.conditions = append(source.conditions, old.conditions...)
		source.volatile = source.volatile || old.volatile
		source.unsupported = source.unsupported || old.unsupported
	}
	return source
}

// scanPreprocessorTokens 按逻辑行识别以井号或其替代拼写开头的指令，
// 普通代码也要检查时间相关宏。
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

// directive 按条件编译的嵌套深度维护守卫条件，保存包含指令时复制当前栈。
// 不能直接推断真假关系的分支保留空条件，交给后续保守检查。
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

// timeMacro 识别随构建时刻或文件时间变化的预定义宏，避免只凭源码摘要推断可复现性。
func timeMacro(s string) bool {
	return s == "__DATE__" || s == "__TIME__" || s == "__TIMESTAMP__"
}

// readPPMacro 区分对象式和函数式宏。只有紧随名称、前面没有空白的左括号才引入形参表。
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

// ppArguments 在配对的括号内按最外层逗号拆分参数，返回右括号后的索引。
// 嵌套调用中的逗号属于内层表达式，括号不平衡时放弃解析。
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

// ppLexer 同时保留原始源码和处理过续行的文本。普通记号从后者读取，
// 原始字符串需回到前者寻找边界。
type ppLexer struct {
	source, text string
	positions    []ppPosition
	pos          int
	invalid      bool
}

// ppPosition 仅在续行删除或三字符组转换改变偏移量时记录坐标，避免为每个普通字节保存位置。
type ppPosition struct{ text, source int }

// newPPLexer 先按需解释三字符组，再移除反斜杠续行。没有转换时直接复用原始文本。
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

// hasPPSplice 快速检查是否需要拼接逻辑行，普通路径或字符串中的单个反斜杠不会触发转换。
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

// ppSpliceEnd 从反斜杠后跳过允许的空白，遇到换行时返回续行后的首字节位置，否则返回 0。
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

// next 读取下一个记号。注释按空白处理，换行仍用于划分指令。
// 字面量整体跳过，防止把字符串或注释里的井号解释成预处理指令。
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

// readQuote 跳过普通字符或字符串字面量中的转义字符。遇到未闭合的行时保留换行，
// 避免吞掉后续指令。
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
	// 字面量的语法错误留给编译器报告。
}

// readNumber 扫描预处理数字，接受数字分隔符和指数符号，避免将它们拆成引号或独立运算符。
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

// rawPrefix 识别 C++ 原始字符串前缀，包括显式指定字符编码的形式。
func rawPrefix(word string) bool {
	return word == "R" || word == "u8R" || word == "uR" || word == "UR" || word == "LR"
}

// readRawQuote 在未经续行转换的源码中按自定义分隔符定位原始字符串末尾，
// 再映射回词法扫描位置。分隔符非法或未闭合时标记输入无法验证。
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

// sourcePosition 查找不晚于当前位置的最近一次偏移变化，将逻辑文本坐标换回原始源码坐标。
func (l *ppLexer) sourcePosition(pos int) int {
	i := sort.Search(len(l.positions), func(i int) bool { return l.positions[i].text > pos })
	if i > 0 {
		previous := l.positions[i-1]
		pos += previous.source - previous.text
	}
	return pos
}

// textPosition 把源码偏移转换为逻辑文本偏移，若位置落在已移除的区域，
// 限制到下一个有效边界。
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

// isPPWord 识别可构成预处理单词的字节，非 ASCII 字节连续保留，避免截断多字节名称。
func isPPWord(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '$' || c >= 128
}

// ppName 检查记号能否作为宏名称处理，数字起始的预处理数不能参与标识符替换。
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
