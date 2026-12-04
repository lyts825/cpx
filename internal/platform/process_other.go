//go:build !windows && !linux && !darwin

package platform

import (
	"errors"
	"os"
	"os/exec"
)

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
