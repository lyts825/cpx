//go:build !windows

package cli

import (
	"context"
	"os/exec"
)

func newEnvProcess(ctx context.Context, tool string, args []string) (*exec.Cmd, error) {
	return exec.CommandContext(ctx, tool, args...), nil
}
