//go:build !windows && !linux

package platform

import (
	"context"
	"errors"
	"os"
	"os/exec"
)

// RunToolCommand 在无法隔离网络访问的宿主上拒绝执行要求离线运行的工具。
func RunToolCommand(ctx context.Context, cmd *exec.Cmd) error {
	return errors.New("OFFLINE_TOOL_UNSUPPORTED: this host cannot isolate toolchain subprocesses from the network")
}

// startCommand 在没有进程组实现的平台上只终止直接子进程。子进程已退出视为取消完成。
func startCommand(cmd *exec.Cmd) (terminate func() error, release func(), err error) {
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	return func() error {
		err := cmd.Process.Kill()
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}, func() {}, nil
}
