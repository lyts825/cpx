package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// 原生生成器受运行时长和输出总量两项限制。即使进程成功退出，
// 也要核对所有结果大小后才能交给后续动作。
const (
	generatorTimeout    = time.Minute
	maxGeneratorOutputs = 64 << 20
)

// GeneratorCommand 描述一次原生生成器调用。
// 输入和输出都用沙箱内的相对名称映射到宿主绝对路径，
// 只有声明的结果会被复制到调用方的暂存区。
type GeneratorCommand struct {
	Executable   string
	RuntimeFiles []string
	Inputs       map[string]string
	Outputs      map[string]string
	Arguments    []string
}

// generatorSandbox 将工具、只读输入和可写输出分区存放。
// 各平台负责把宿主路径转换为进程可见路径，并提供受限启动和清理操作。
type generatorSandbox struct {
	tools, input, output string
	argument             func(string) string
	run                  func(context.Context, *exec.Cmd) error
	close                func() error
}

// RunGeneratorCommand 在文件系统和网络隔离下运行原生构建产物，设置总超时并限制诊断输出。
// 调用方提供独立的结果暂存区，隔离能力不可用时直接报错。
func RunGeneratorCommand(ctx context.Context, request GeneratorCommand) (resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, generatorTimeout)
	defer cancel()
	if err := validateGeneratorCommand(request); err != nil {
		return err
	}
	sandbox, err := openGeneratorSandbox(ctx)
	if err != nil {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: cannot confine native generator: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, sandbox.close()) }()
	program, err := stageGeneratorCommand(ctx, request, sandbox)
	if err != nil {
		return err
	}
	args, err := generatorCommandArgs(request, sandbox)
	if err != nil {
		return err
	}
	cwd := sandbox.argument(sandbox.output)
	cmd := exec.CommandContext(ctx, sandbox.argument(program), args...)
	cmd.Dir = cwd
	// 从固定环境开始，将主目录和临时目录指向输出区，避免继承调用者的搜索路径与用户配置。
	cmd.Env = []string{"PATH=", "LC_ALL=C", "LANG=C", "TZ=UTC", "HOME=" + cwd, "TMPDIR=" + cwd, "TEMP=" + cwd, "TMP=" + cwd}
	cmd.Env = append(cmd.Env, generatorRuntimeEnvironment(sandbox.argument(sandbox.tools))...)
	var diagnostics generatorLog
	cmd.Stdout, cmd.Stderr = &diagnostics, &diagnostics
	if err := sandbox.run(ctx, cmd); err != nil {
		if diagnostic := diagnostics.text(); diagnostic != "" {
			return fmt.Errorf("%w\n%s", err, diagnostic)
		}
		return err
	}
	return collectGeneratorOutputs(ctx, sandbox.output, request.Outputs)
}

// validateGeneratorCommand 要求显式指定可执行文件和输出。
// 沙箱名称必须是规范、可在本地解析的相对路径，映射到的宿主路径必须为绝对路径。
func validateGeneratorCommand(request GeneratorCommand) error {
	if !filepath.IsAbs(request.Executable) || len(request.Outputs) == 0 {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator needs an absolute executable and declared outputs")
	}
	for _, paths := range []map[string]string{request.Inputs, request.Outputs} {
		for _, name := range slices.Sorted(maps.Keys(paths)) {
			if name == "." || filepath.ToSlash(filepath.Clean(name)) != name || !filepath.IsLocal(name) || strings.ContainsAny(name, "\\:\x00") || !filepath.IsAbs(paths[name]) {
				return fmt.Errorf("invalid native generator file %q", name)
			}
		}
	}
	return nil
}

// stageGeneratorCommand 分别复制程序、运行库和输入，并预建声明输出的父目录。
// 只给主程序添加执行位，工具和输入使用不同的单文件上限。
func stageGeneratorCommand(ctx context.Context, request GeneratorCommand, sandbox *generatorSandbox) (string, error) {
	program := filepath.Join(sandbox.tools, filepath.Base(request.Executable))
	for i, file := range append([]string{request.Executable}, request.RuntimeFiles...) {
		mode := fs.FileMode(0o444)
		if i == 0 {
			mode = 0o555
		}
		if err := copyGeneratorFile(ctx, file, filepath.Join(sandbox.tools, filepath.Base(file)), mode, 2<<30); err != nil {
			return "", fmt.Errorf("stage native generator runtime: %w", err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(request.Inputs)) {
		dest := filepath.Join(sandbox.input, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return "", err
		}
		if err := copyGeneratorFile(ctx, request.Inputs[name], dest, 0o444, 64<<20); err != nil {
			return "", err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(request.Outputs)) {
		if err := os.MkdirAll(filepath.Join(sandbox.output, filepath.Dir(filepath.FromSlash(name))), 0o700); err != nil {
			return "", err
		}
	}
	return program, nil
}

// generatorCommandArgs 在参数副本中解析声明过的输入和输出占位符。
// 以输出目录为工作目录计算相对路径，避免把宿主暂存根写入参数。
func generatorCommandArgs(request GeneratorCommand, sandbox *generatorSandbox) ([]string, error) {
	args := slices.Clone(request.Arguments)
	for i, arg := range args {
		for _, slot := range []struct {
			prefix, root string
			files        map[string]string
		}{{"${input:", sandbox.input, request.Inputs}, {"${output:", sandbox.output, request.Outputs}} {
			name, found := strings.CutPrefix(arg, slot.prefix)
			if !found {
				continue
			}
			name, closed := strings.CutSuffix(name, "}")
			if !closed || slot.files[name] == "" {
				return nil, fmt.Errorf("undeclared native generator argument %q", arg)
			}
			relative, err := filepath.Rel(sandbox.output, filepath.Join(slot.root, filepath.FromSlash(name)))
			if err != nil {
				return nil, err
			}
			args[i] = relative
		}
	}
	return args, nil
}

// copyGeneratorFile 仅复制大小受限的常规文件，并以排他创建防止覆盖。打开后复核文件身份，
// 复制时额外尝试读取一个字节，以发现长度变化。
func copyGeneratorFile(ctx context.Context, source, target string, mode fs.FileMode, limit int64) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return fmt.Errorf("native generator file %q must be regular and no larger than %d bytes", source, limit)
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !os.SameFile(opened, info) {
		return fmt.Errorf("native generator file %q changed while opening", source)
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, out.Close()) }()
	size, err := io.Copy(out, io.LimitReader(generatorReader{ctx, in}, info.Size()+1))
	if err == nil && size != info.Size() {
		err = fmt.Errorf("native generator file %q changed while reading", source)
	}
	return err
}

// generatorReader 让长文件复制能在两次读取之间响应命令取消。
type generatorReader struct {
	ctx context.Context
	in  io.Reader
}

// Read 读取下一块之前检查上下文。已进入的底层读取仍由原始读取器完成。
func (r generatorReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.in.Read(data)
}

// collectGeneratorOutputs 先核对整个输出树的名称、类型、合计大小和完整性，
// 再按名称顺序复制。额外目录也必须是已声明文件的祖先。
func collectGeneratorOutputs(ctx context.Context, root string, outputs map[string]string) error {
	parent := map[string]bool{".": true}
	for name := range outputs {
		for dir := filepath.Dir(filepath.FromSlash(name)); dir != "."; dir = filepath.Dir(dir) {
			parent[dir] = true
		}
	}
	var total int64
	present := make(map[string]bool, len(outputs))
	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		if entry.IsDir() && parent[r] {
			return nil
		}
		name := filepath.ToSlash(r)
		if outputs[name] == "" || !entry.Type().IsRegular() {
			return fmt.Errorf("native generator created undeclared or unsafe output %q", name)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		if total > maxGeneratorOutputs {
			return fmt.Errorf("native generator outputs exceed %d bytes", maxGeneratorOutputs)
		}
		present[name] = true
		return nil
	})
	if err != nil {
		return err
	}
	// 把缺失检查和复制分成两轮，避免到复制后半程才发现生成器漏写了某个必需输出。
	for _, name := range slices.Sorted(maps.Keys(outputs)) {
		if !present[name] {
			return fmt.Errorf("native generator did not create output %q", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(outputs)) {
		if err := copyGeneratorFile(ctx, filepath.Join(root, filepath.FromSlash(name)), outputs[name], 0o644, maxGeneratorOutputs); err != nil {
			return err
		}
	}
	return nil
}

// generatorLog 合并并发写入的标准输出和标准错误，只为失败诊断保留有限前缀。
type generatorLog struct {
	mu   sync.Mutex
	data []byte
}

// Write 最多保存前 32 KiB，超出部分直接丢弃并报告消费完整输入，避免日志截断干扰子进程。
func (l *generatorLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	const limit = 32 << 10
	l.data = append(l.data, data[:min(len(data), limit-len(l.data))]...)
	return len(data), nil
}

// text 去除不适合直接显示的控制字符和首尾空白，保留换行及制表符以维持诊断的可读性。
func (l *generatorLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < ' ' && r != '\r' && r != '\n' && r != '\t' || r == 127 {
			return -1
		}
		return r
	}, string(l.data)))
}
