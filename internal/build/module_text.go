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

// scanPreprocessedModule 从预处理后的有效词法单元中提取模块关系，
// 也处理以文本方式包含的头文件中的声明。
func scanPreprocessedModule(input io.Reader) (moduleUnit, error) {
	reader := bufio.NewReader(input)
	var lexer moduleLexer
	var scan moduleStatements
	for {
		line, err := reader.ReadString('\n')
		if parseErr := lexer.line(line, scan.token); parseErr != nil {
			return moduleUnit{}, parseErr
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

// moduleLineMarker 解析预处理器行标记，跳过文件名内的转义引号，
// 区分进入头文件和返回上级文件的标志。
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

// moduleLexer 保存跨行的原始字符串结束符和块注释状态，避免在文字内容中误认模块声明。
type moduleLexer struct {
	rawEnd  string
	comment bool
}

// moduleLiteral 用单一标记代替完整字面量，
// 保留其语法位置并避免解析跨行原始字符串里的关键词。
const moduleLiteral = "\x00literal"

// line 从一行预处理结果中发出标识符和标点。跳过注释与指令，按实际分隔符恢复跨行状态。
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
			// C++ 数字中的单引号是数位分隔符，需随数字一起消费，不能当作字符字面量起点。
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

// moduleQuote 识别带编码前缀的字符串和字符字面量，
// 返回含起始引号的字节数及是否为原始字符串。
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

// moduleQuotedRest 跳过普通字面量和其中的转义字符，返回闭引号之后的文本。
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

// moduleStatements 只为可能的顶层模块声明暂存词法单元。
// member 记录所属模块以解析相对分区名。
type moduleStatements struct {
	unit     moduleUnit
	member   string
	depth    int
	ordinary bool
	tokens   []string
}

// token 跟踪花括号深度，在顶层分号处提交一条候选声明，其他普通语句不累积内容。
func (s *moduleStatements) token(token string) error {
	// Clang 23 使用保留字保存预处理后的模块语义。将其还原成旧版 Clang 和 Zig 使用的关键词。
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

// statement 解析可选的 export 和属性，区分提供模块、导入模块及分区引用，
// 拒绝不支持的头文件单元。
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
	// module :private 标记当前接口的私有片段。具名分区声明必须显式给出主模块名。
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
		// 非分区实现单元隐式导入主接口，即使源码中没有单独的 import 声明也要记录这条边。
		s.unit.requires = append(s.unit.requires, name)
	}
	return nil
}

// moduleNameTokens 按标识符与分隔符交替的规则重组模块名。最多允许一个分区分隔符，
// 并单独标识相对分区。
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

// validModuleName 分别检查主模块和可选分区中以点分隔的每一段，不接受空段。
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

// validModuleIdentifier 逐个 Unicode 码点检查模块名的单段标识符，
// 对首字符施加更严格的限制。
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

// moduleIdentStart 允许下划线和 Unicode 字母作为标识符首字符。
func moduleIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

// moduleIdentContinue 在首字符集合之外允许数字和组合标记出现在标识符后部。
func moduleIdentContinue(r rune) bool {
	return moduleIdentStart(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}
