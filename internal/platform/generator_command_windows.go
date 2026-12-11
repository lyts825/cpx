package platform

import (
	"context"
	"errors"
	"path/filepath"
)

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

func generatorRuntimeEnvironment(string) []string { return nil }
