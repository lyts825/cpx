package platform

import (
	"context"
	"errors"
	"path/filepath"
)

// openGeneratorSandbox 复用 Windows 工具沙箱，工具和输入目录对应用容器只读，
// 工作目录用于写入输出。传给子进程的路径换成会话映射的盘符。
func openGeneratorSandbox(ctx context.Context) (_ *generatorSandbox, resultErr error) {
	session, err := OpenWindowsToolSandbox(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, session.Close())
		}
	}()
	sandbox := &generatorSandbox{tools: filepath.Join(session.Root, "tool"), input: filepath.Join(session.Root, "input"), output: filepath.Join(session.Root, "work"),
		argument: func(path string) string {
			relative, _ := filepath.Rel(session.Root, path)
			return filepath.Join(session.Drive, relative)
		}, close: session.Close, run: session.runGenerator}
	for _, dir := range []string{sandbox.tools, sandbox.input} {
		if err := session.MkdirReadOnly(dir); err != nil {
			return nil, err
		}
	}
	return sandbox, nil
}

// generatorRuntimeEnvironment 这里不额外设置运行库搜索变量，
// 可执行文件与运行库已暂存到同一目录。
func generatorRuntimeEnvironment(string) []string { return nil }
