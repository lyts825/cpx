package build

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

const responseThreshold = 8000

var gnuResponseEscapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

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
		// Zig 0.14 treats apostrophes as quote delimiters even inside double
		// quotes. Pass unrepresentable arguments directly with their options.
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

// Paired arguments emitted by cpx's native driver must stay in one argv
// segment so that Zig forwards both tokens to Clang.
func zigSeparateArgument(arg string) bool {
	switch arg {
	case "-I", "-isystem", "-MF", "-MT", "-target", "-x", "-o", "-T", "-Xlinker":
		return true
	}
	return false
}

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

func gnuResponseArgument(arg string) string {
	return `"` + gnuResponseEscapes.Replace(arg) + `"`
}

// Zig preserves backslashes except when they immediately precede a quote.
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
