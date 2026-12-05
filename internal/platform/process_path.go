package platform

import (
	"errors"
	"os/exec"
	"path/filepath"
)

// PrepareProcessPaths adapts paths used to start the child. Arguments naming
// compiler inputs and outputs keep their original, absolute spellings.
func PrepareProcessPaths(cmd *exec.Cmd, toolRoot string) (func() error, error) {
	dir, closeDir, err := ShortProcessPath(cmd.Dir, filepath.Dir(cmd.Dir))
	if err != nil {
		return nil, err
	}
	path, closePath, err := executableProcessPath(cmd.Path, toolRoot)
	if err != nil {
		if closeDir != nil {
			err = errors.Join(err, closeDir())
		}
		return nil, err
	}
	if len(cmd.Args) != 0 && cmd.Args[0] == cmd.Path {
		cmd.Args[0] = path
	}
	cmd.Dir, cmd.Path = dir, path
	if closeDir == nil {
		return closePath, nil
	}
	if closePath == nil {
		return closeDir, nil
	}
	return func() error { return errors.Join(closePath(), closeDir()) }, nil
}
