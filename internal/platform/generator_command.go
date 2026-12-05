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

const (
	generatorTimeout    = time.Minute
	maxGeneratorOutputs = 64 << 20
)

// GeneratorCommand runs one admitted native tool with separately staged input
// files and only the declared output files returned to its caller.
type GeneratorCommand struct {
	Executable   string
	RuntimeFiles []string
	Inputs       map[string]string
	Outputs      map[string]string
	Arguments    []string
}

type generatorSandbox struct {
	tools, input, output string
	argument             func(string) string
	run                  func(context.Context, *exec.Cmd) error
	close                func() error
}

// RunGeneratorCommand always uses a filesystem and network sandbox. Its
// caller supplies a native build product and an isolated destination stage.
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

type generatorReader struct {
	ctx context.Context
	in  io.Reader
}

func (r generatorReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.in.Read(data)
}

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

type generatorLog struct {
	mu   sync.Mutex
	data []byte
}

func (l *generatorLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	const limit = 32 << 10
	l.data = append(l.data, data[:min(len(data), limit-len(l.data))]...)
	return len(data), nil
}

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
