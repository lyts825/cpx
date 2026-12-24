package build

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"kaede/internal/actioncache"
)

// undefinedMacroProbe 按需向实际编译器查询预定义宏，首次查询结果由后续调用共享。
// 只预处理空文件，不载入项目头文件或运行配置脚本。探测失败时无法证明宏未定义，
// 编译将放弃复用。
func (b executor) undefinedMacroProbe(ctx context.Context, dir, tool string, flags []string) func(string) bool {
	probe := sync.OnceValue(func() map[string]bool {
		for _, arg := range flags {
			if strings.HasPrefix(arg, "-include") || strings.HasPrefix(arg, "-imacros") || strings.HasPrefix(arg, "-fmodule") {
				return nil
			}
		}
		if b.scratch == nil || b.scratch.prepare() != nil {
			return nil
		}
		file, err := os.CreateTemp(b.stage, "predefined-*.c")
		if err != nil {
			return nil
		}
		defer os.Remove(file.Name())
		if file.Close() != nil {
			return nil
		}
		args := append(scanFlags(flags), "-E", "-dM", file.Name())
		var out bytes.Buffer
		if err := b.commandOutput(ctx, dir, tool, args, &out); err != nil {
			return nil
		}
		names := map[string]bool{}
		for line := range strings.SplitSeq(out.String(), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			def, ok := strings.CutPrefix(line, "#define ")
			if !ok {
				return nil
			}
			name, _, _ := strings.Cut(def, " ")
			name, _, _ = strings.Cut(name, "(")
			names[name] = true
		}
		if !names["__clang__"] {
			return nil
		}
		return names
	})
	return func(name string) bool { defined := probe(); return defined != nil && !defined[name] }
}

// scanCompileInputs 用一次预处理收集头文件依赖和时间宏诊断。
// 对带预处理的汇编同时审查展开后的汇编指令。
func (b executor) scanCompileInputs(ctx context.Context, dir, tool string, flags []string, source, dep string, preprocessedAssembly bool) error {
	var dates datePragmaAudit
	var assembler assemblyAudit
	var output io.Writer = &dates
	if preprocessedAssembly {
		source = filepath.ToSlash(source)
		output = io.MultiWriter(&dates, &assembler)
	}
	// 单独用 -M 会抑制警告，包括实际展开的日期和时间宏，因此用 -E 配合 -MD。
	args := append(scanFlags(flags), "-E", "-MD", "-MF", dep, "-MT", "cpx-target", "-Wsystem-headers", "-Werror=date-time", source)
	if err := b.commandOutput(ctx, dir, tool, args, output); err != nil {
		if strings.Contains(err.Error(), "[-Werror,-Wdate-time]") {
			return actioncache.ErrTimeMacro
		}
		return err
	}
	dates.finishLine()
	if dates.suppressed {
		return fmt.Errorf("%w: compiler input disables the diagnostic", actioncache.ErrTimeMacro)
	}
	if preprocessedAssembly {
		if reason := assembler.reason(); reason != "" {
			return actioncache.UnverifiedInput(assemblyAuditReason + ": " + reason)
		}
	}
	return nil
}

// datePragmaAudit 在预处理输出中检查可能降低时间宏诊断级别的 pragma，
// 包括宏展开后的 _Pragma。
// 只保留每行的开头，避免把整个翻译单元载入内存。
type datePragmaAudit struct {
	line       [512]byte
	size       int
	suppressed bool
}

// Write 组合跨写入边界的行前缀。发现诊断被抑制后继续接收数据，以便编译器正常完成输出。
func (a *datePragmaAudit) Write(data []byte) (int, error) {
	size := len(data)
	for len(data) > 0 && !a.suppressed {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		a.size += copy(a.line[a.size:], line)
		if !complete {
			break
		}
		a.finishLine()
		data = rest
	}
	return size, nil
}

// finishLine 识别 Clang 和 GCC 的诊断调整指令，检查后重置行缓冲，
// 最后一行也可由调用方主动提交。
func (a *datePragmaAudit) finishLine() {
	if a.suppressed {
		return
	}
	line := bytes.TrimLeft(a.line[:a.size], " \t")
	a.size = 0
	if len(line) == 0 || line[0] != '#' {
		return
	}
	fields := strings.Fields(string(line[1:]))
	if len(fields) < 4 || fields[0] != "pragma" || (fields[1] != "clang" && fields[1] != "GCC") || fields[2] != "diagnostic" {
		return
	}
	if fields[3] != "ignored" && fields[3] != "warning" {
		return
	}
	// 选项被截断时无法确认诊断仍然有效，按可能被抑制处理。Clang 通常输出短指令。
	a.suppressed = len(fields) < 5 || !strings.HasSuffix(fields[4], `"`) ||
		fields[4] == `"-Wdate-time"` || fields[4] == `"-Weverything"`
}
