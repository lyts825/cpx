//go:build !windows && !unix

package platform

import (
	"errors"
	"os/exec"
)

func PrivateDirectory(path string) error { return errors.ErrUnsupported }
func Detach(cmd *exec.Cmd)               {}
