//go:build linux

package platform

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// startCommand 在 Linux 上为非交互式命令创建独立进程组，取消时通过负进程号终止整个组。
// 交互式命令只直接终止子进程。
func startCommand(cmd *exec.Cmd) (terminate func() error, release func(), err error) {
	foreground := false
	if input, ok := cmd.Stdin.(*os.File); ok {
		_, ttyErr := unix.IoctlGetInt(int(input.Fd()), unix.TIOCGPGRP)
		foreground = ttyErr == nil
	}
	if !foreground {
		attrs := syscall.SysProcAttr{Setpgid: true}
		if cmd.SysProcAttr != nil {
			attrs = *cmd.SysProcAttr
			attrs.Setpgid = true
		}
		cmd.SysProcAttr = &attrs
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	if foreground {
		// 让交互式子进程留在前台组以便读取控制终端。键盘中断也会直接送达该组。
		return func() error {
			err := cmd.Process.Kill()
			if errors.Is(err, os.ErrProcessDone) {
				return nil
			}
			return err
		}, func() {}, nil
	}
	return func() error {
		err := unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		return err
	}, func() {}, nil
}
