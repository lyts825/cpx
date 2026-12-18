//go:build !windows

package cli

import (
	"context"
	"os/exec"
)

// newEnvProcess 在非 Windows 平台直接以参数数组启动环境程序，保留各个参数的边界，
// 无需经过 Shell 解释。
func newEnvProcess(ctx context.Context, tool string, args []string) (*exec.Cmd, error) {
	return exec.CommandContext(ctx, tool, args...), nil
}
