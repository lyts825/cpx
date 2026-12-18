package actioncache

import (
	"slices"
	"strings"
)

// 分别限制单次展开产生的候选数量和每份宏文本的长度，控制参数组合造成的增长。
const (
	maxPPMacroVariants = 32
	maxPPMacroTokens   = 4096
)

// ppIntegerBuiltins 列出已支持 Clang 目标上可能出现的整数宏取值。
// nil 表示标准头会识别该名称，
// 但这些目标不会预定义它。源码和命令行中的同名定义仍需另行枚举。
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

// ppBuiltinValues 将每种内置宏取值转换为独立定义。空字符串表示宏存在但展开为空，
// 不能当作宏不存在。
func ppBuiltinValues(values ...string) []ppMacro {
	defs := make([]ppMacro, len(values))
	for i, value := range values {
		if value != "" {
			defs[i].body = []ppToken{{text: value}}
		}
	}
	return defs
}

// expandPPMacro 枚举一个宏定义在当前位置可能产生的替换结果，返回尚未消费的后续记号。
// applies 区分当前是否构成调用，valid 表示能否可靠地验证这次展开。
func (p ppProof) expandPPMacro(m ppMacro, tail []ppToken, depth int) (bodies [][]ppToken, remaining []ppToken, applies, valid bool) {
	var args [][]ppToken
	remaining = tail
	if m.function {
		if len(tail) == 0 || tail[0].text != "(" {
			return nil, nil, false, false
		}
		parsed, end, ok := ppArguments(tail)
		// 固定返回 0 或 1 的可变参数宏不读取参数内容，即使无法解析形参也能处理。
		// 同名的其他定义仍需逐个验证。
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

	// 字符串化使用实参原始记号。只处理已确定的单个标识符，避免歧义空白和转义。
	// 外层转发宏会枚举实参形式，最终得到的文件名还要交给 verifyHeader 检查。
	if m.function && len(m.params) == 1 && len(m.body) == 2 && m.body[0].text == "#" &&
		m.body[1].text == m.params[0] && len(args[0]) == 1 {
		t := args[0][0]
		if !t.unresolved && ppName(t.text) && !ppPredefinedName(t.text) && !isPPBuiltin(t.text) && len(t.text) <= maxHeaderSpellingBytes {
			return [][]ppToken{{{text: "\"" + t.text + "\""}}}, remaining, true, true
		}
	}

	// 紧邻拼接运算符的参数使用原始记号，其他位置先展开实参再代入。
	// 包装宏转发给另一个执行拼接的宏时，这两种次序可能产生不同的文件名。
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
					// 空实参保留一个临时占位记号，完成拼接后再移除，避免误拼接到更早的记号。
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
		// 每个参数可能有多个合法值。创建组合前先检查乘积上限，防止展开数量过大。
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

// ppArgumentVariants 定义来自编译器读取的所有文件，不能假设其中某一条一定生效。
// 保留原始实参并枚举有界的替换结果，任何分支无法验证都不能据此复用缓存。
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

// markUnresolved 标记可能由编译器驱动预定义、但尚无可枚举取值的名称，
// 供字符串化及拼接检查使用。
func (p ppProof) markUnresolved(tokens []ppToken) {
	for i := range tokens {
		name := tokens[i].text
		_, knownIntegerBuiltin := ppIntegerBuiltins[name]
		if !ppName(name) || probeName(name) || len(p.macros[name]) != 0 || knownIntegerBuiltin {
			continue
		}
		// 源文件中看不到驱动提供的全部定义。不能假定未知预定义宏经过转发后仍保持原样。
		tokens[i].unresolved = ppPredefinedName(name)
	}
}

// ppPredefinedName 识别常见目标平台、编译器和调用约定的预定义名称，
// 普通用户标识符仍保留原拼写。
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

// ppPasteTokens 在当前宏体中就地拼接相邻记号。
// 操作数不完整、仍有未知替换或结果不是单个可识别记号时失败。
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

// ppPasteWord 拼接结果只允许单个标识符或预处理数字。对数字再次分词，
// 确认没有剩余标点或其他记号。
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
