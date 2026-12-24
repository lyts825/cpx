package build

import (
	"fmt"
	"strings"

	"kaede/internal/model"
)

// renderEmbedded 将输入逐字节展开成 C 数组，按输出名与符号生成防重宏。
// 空输入仍提供有效数组，长度为零。
func renderEmbedded(generator model.Generator, input []byte) ([]byte, error) {
	if len(input) > maxGeneratorFile/6 {
		return nil, fmt.Errorf("embed input exceeds %d bytes", maxGeneratorFile/6)
	}
	guard := "CPX_EMBED_" + strings.ToUpper(digest(generator.Outputs[0] + "\x00" + generator.Symbol)[:24])
	var result strings.Builder
	fmt.Fprintf(&result, "#ifndef %s\n#define %s\n\n#include <stddef.h>\n\nstatic const unsigned char %s[] = {\n", guard, guard, generator.Symbol)
	if len(input) == 0 {
		result.WriteString("    0x00,\n")
	}
	for i, value := range input {
		if i%12 == 0 {
			result.WriteString("    ")
		}
		fmt.Fprintf(&result, "0x%02x,", value)
		if i%12 == 11 || i == len(input)-1 {
			result.WriteByte('\n')
		} else {
			result.WriteByte(' ')
		}
	}
	fmt.Fprintf(&result, "};\nstatic const size_t %s_size = %d;\n\n#endif\n", generator.Symbol, len(input))
	return []byte(result.String()), nil
}

// renderGeneratorTemplate 将 CRLF 规范为 LF，单次替换模板变量。未知变量立即报错，
// 写入替换值和尾部前分别检查大小。
func renderGeneratorTemplate(input []byte, variables map[string]string) ([]byte, error) {
	if strings.ContainsRune(string(input), 0) {
		return nil, fmt.Errorf("template contains a NUL byte")
	}
	var result strings.Builder
	contents := strings.ReplaceAll(string(input), "\r\n", "\n")
	start := 0
	for _, token := range templateVariable.FindAllStringIndex(contents, -1) {
		name := contents[token[0]+1 : token[1]-1]
		value, exists := variables[name]
		if !exists {
			return nil, fmt.Errorf("unknown template variable %q", name)
		}
		if result.Len()+token[0]-start+len(value) > maxGeneratorFile {
			return nil, fmt.Errorf("generated template exceeds %d bytes", maxGeneratorFile)
		}
		result.WriteString(contents[start:token[0]])
		result.WriteString(value)
		start = token[1]
	}
	if result.Len()+len(contents)-start > maxGeneratorFile {
		return nil, fmt.Errorf("generated template exceeds %d bytes", maxGeneratorFile)
	}
	result.WriteString(contents[start:])
	return []byte(result.String()), nil
}
