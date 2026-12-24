package build

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/model"
)

// staticProbe 判断能否从目标数据布局或编译期常量得到结果，无需链接或运行程序。
func staticProbe(kind string) bool {
	return kind == "sizeof" || kind == "endian" || kind == "define"
}

// staticProbeSource 将类型大小或宏存在性编码为保留的全局常量，
// 字节序探测只需要目标数据布局。
func staticProbeSource(probe model.Probe, marker string) string {
	var source strings.Builder
	if probe.Header != "" {
		fmt.Fprintf(&source, "#include <%s>\n", probe.Header)
	}
	if probe.Kind == "endian" {
		return source.String()
	}
	if probe.Kind == "sizeof" {
		fmt.Fprintf(&source, "typedef %s %s_type;\n", strings.TrimSpace(probe.Type), marker)
	}
	if probe.Language == "c++" {
		source.WriteString("extern \"C\" {\nextern ")
	}
	fmt.Fprintf(&source, "const unsigned long long %s __attribute__((used)) =\n", staticProbeSymbol(marker))
	if probe.Kind == "sizeof" {
		fmt.Fprintf(&source, "sizeof(%s_type)\n", marker)
	} else {
		fmt.Fprintf(&source, "#ifdef %s\n1\n#else\n0\n#endif\n", probe.Symbol)
	}
	source.WriteString(";\n")
	if probe.Language == "c++" {
		source.WriteString("}\n")
	}
	return source.String()
}

// staticProbeSymbol 给每个探测的常量加专用后缀，便于在中间表示里精确定位。
func staticProbeSymbol(marker string) string { return marker + "_value" }

// readStaticProbeResult 解析 LLVM 数据布局的大小端标志或具名 i64 常量。
// 缺少记录或格式错误时不推测默认值。
func readStaticProbeResult(probe model.Probe, marker, ir string) (string, error) {
	key := "@" + staticProbeSymbol(marker) + " = "
	if probe.Kind == "endian" {
		key = "target datalayout = "
	}
	for line := range strings.SplitSeq(ir, "\n") {
		value, ok := strings.CutPrefix(line, key)
		if !ok {
			continue
		}
		if probe.Kind == "endian" {
			layout, err := strconv.Unquote(strings.TrimSpace(value))
			order, _, _ := strings.Cut(layout, "-")
			if err != nil || (order != "e" && order != "E") {
				return "", fmt.Errorf("invalid LLVM data layout %q", value)
			}
			if (order == "e") == (probe.ByteOrder == "little") {
				return "1", nil
			}
			return "0", nil
		}
		fields := strings.Fields(value)
		at := slices.Index(fields, "constant")
		if at >= 0 && at+2 < len(fields) && fields[at+1] == "i64" {
			result := strings.TrimSuffix(fields[at+2], ",")
			if validProbeResult(probe.Kind, result) {
				return result, nil
			}
		}
		return "", fmt.Errorf("invalid LLVM probe constant %q", value)
	}
	return "", fmt.Errorf("LLVM probe output is missing %s", strings.TrimSpace(key))
}

// validProbeResult 要求布尔结果严格为零或一，sizeof 结果须为无前导零的正十进制整数。
func validProbeResult(kind, value string) bool {
	if kind != "sizeof" {
		return value == "0" || value == "1"
	}
	n, err := strconv.ParseUint(value, 10, 64)
	return err == nil && n != 0 && strconv.FormatUint(n, 10) == value
}
