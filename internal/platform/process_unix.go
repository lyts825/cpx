//go:build linux || darwin

package platform

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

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
		// Keep an interactive child in the foreground group so it can read the
		// controlling terminal. Keyboard interrupts reach that group directly.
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
