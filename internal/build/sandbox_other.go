//go:build !windows

package build

import (
	"context"
	"io"
)

type nativeToolSandbox struct{}

func (*nativeToolSandbox) close() error { return nil }

func (b executor) sandboxCommand(context.Context, string, string, []string, io.Writer, io.Writer) (bool, error) {
	return false, nil
}
