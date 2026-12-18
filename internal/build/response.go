package build

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

// responseThreshold 是按参数字节数估算的切换阈值，超过后尝试改用响应文件。
const responseThreshold = 8000

// gnuResponseEscapes 生成 GNU 风格响应文件时同时转义反斜杠和双引号，
// 使带空格的路径仍能作为单一参数读取。
var gnuResponseEscapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// responseArguments 将长参数序列按驱动支持的语法写入响应文件，保留必须直接传递的前缀。
// 即使中途失败也返回已创建的文件名，供调用方统一清理。
func (b executor) responseArguments(tool string, args []string) ([]string, []string, error) {
	size := len(tool)
	for _, arg := range args {
		size += len(arg) + 1
	}
	if len(args) == 0 || size <= responseThreshold || moduleScannerExecutable(tool) {
		return args, nil, nil
	}

	prefix := []string{"--rsp-quoting=posix"}
	quote := gnuResponseArgument
	zigCompiler := false
	if b.opt.Tools.GCC() || b.opt.Tools.HostGNU() && strings.EqualFold(tool, b.opt.Tools.AR) {
		prefix = nil
	}
	if b.opt.Tools.CL() {
		prefix = nil
		quote = zigResponseArgument
	}
	if zigToolchain(b.opt.Tools) {
		subcommand := args[0]
		prefix = []string{subcommand}
		if subcommand == "ar" {
			prefix = append(prefix, "--rsp-quoting=posix")
		} else {
			quote = zigResponseArgument
			zigCompiler = true
		}
		args = args[1:]
	}

	var files []string
	write := func(group []string) error {
		if len(group) == 0 {
			return nil
		}
		name, err := writeResponseFile(b.stage, group, quote)
		if name != "" {
			files = append(files, name)
			prefix = append(prefix, "@"+name)
		}
		return err
	}
	if zigCompiler {
		// Zig 0.14 在双引号内也将单引号视作分隔符。含单引号的参数与关联选项需一起直传，
		// 其余连续参数仍按原顺序写入文件。
		start := 0
		for i := 0; i < len(args); {
			end := i + 1
			if end < len(args) && zigSeparateArgument(args[i]) {
				end++
			}
			group := args[i:end]
			if slices.ContainsFunc(group, func(arg string) bool { return strings.ContainsRune(arg, '\'') }) {
				if err := write(args[start:i]); err != nil {
					return nil, files, err
				}
				prefix = append(prefix, group...)
				start = end
			}
			i = end
		}
		args = args[start:]
	}
	err := write(args)
	return prefix, files, err
}

// zigSeparateArgument 识别由两个参数组成的选项，分组时必须一起传给 Zig，
// 才能完整转交给 Clang。
func zigSeparateArgument(arg string) bool {
	switch arg {
	case "-I", "-isystem", "-MF", "-MT", "-target", "-x", "-o", "-T", "-Xlinker":
		return true
	}
	return false
}

// writeResponseFile 每行写入一个按驱动规则引用的参数。
// 写入或关闭失败时仍保留路径供外层删除。
func writeResponseFile(dir string, args []string, quote func(string) string) (string, error) {
	response, err := os.CreateTemp(dir, "native-*.rsp")
	if err != nil {
		return "", err
	}
	name := response.Name()
	writer := bufio.NewWriter(response)
	for _, arg := range args {
		if _, err := fmt.Fprintln(writer, quote(arg)); err != nil {
			return name, errors.Join(err, response.Close())
		}
	}
	return name, errors.Join(writer.Flush(), response.Close())
}

// gnuResponseArgument 先转义反斜杠与双引号，再用双引号包住整个参数，保留空格和空参数。
func gnuResponseArgument(arg string) string {
	return `"` + gnuResponseEscapes.Replace(arg) + `"`
}

// zigResponseArgument 按 Zig 规则保留普通反斜杠。紧靠双引号的反斜杠需成倍写出，
// 内嵌引号另加一个转义字符，末尾的闭引号则直接结束参数。
func zigResponseArgument(arg string) string {
	var quoted strings.Builder
	quoted.WriteByte('"')
	backslashes := 0
	for i := range len(arg) {
		char := arg[i]
		if char == '\\' {
			backslashes++
			continue
		}
		if char == '"' {
			backslashes = 2*backslashes + 1
		}
		quoted.WriteString(strings.Repeat(`\`, backslashes))
		quoted.WriteByte(char)
		backslashes = 0
	}
	quoted.WriteString(strings.Repeat(`\`, 2*backslashes))
	quoted.WriteByte('"')
	return quoted.String()
}
