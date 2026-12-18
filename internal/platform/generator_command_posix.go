//go:build linux && (amd64 || arm64)

package platform

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

// openGeneratorSandbox 在解析过的临时根目录下分开创建工具、输入和输出目录。
// 初始化失败立即清理，成功后由调用方在运行结束时关闭。
func openGeneratorSandbox(ctx context.Context) (_ *generatorSandbox, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	temp, err := os.MkdirTemp("", "cpx-native-generator-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, RemoveAll(temp))
		}
	}()
	root, err := filepath.EvalSymlinks(temp)
	if err != nil {
		return nil, err
	}
	sandbox := &generatorSandbox{tools: filepath.Join(root, "tool"), input: filepath.Join(root, "input"), output: filepath.Join(root, "output"),
		argument: func(path string) string { return path }, close: func() error { return RemoveAll(root) }}
	for _, dir := range []string{sandbox.tools, sandbox.input, sandbox.output} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return nil, err
		}
	}
	sandbox.run = func(ctx context.Context, cmd *exec.Cmd) error {
		return runConfinedGenerator(ctx, cmd, sandbox.tools, sandbox.input, sandbox.output)
	}
	return sandbox, nil
}
