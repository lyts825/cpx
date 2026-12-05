//go:build linux && !amd64 && !arm64

package platform

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
)

func RunToolCommand(ctx context.Context, _ *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: Linux network isolation is unavailable on %s", runtime.GOARCH)
}
