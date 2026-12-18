//go:build linux && !amd64 && !arm64

package platform

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
)

// RunToolCommand 在未提供对应架构隔离规则的 Linux 宿主上拒绝启动工具，
// 已取消的请求优先报告上下文错误。
func RunToolCommand(ctx context.Context, _ *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: Linux network isolation is unavailable on %s", runtime.GOARCH)
}
