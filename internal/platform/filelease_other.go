//go:build !windows && !darwin && !linux && !dragonfly && !freebsd && !illumos && !netbsd && !openbsd

package platform

import (
	"errors"
	"os"
)

func tryLockFile(path string, _ LeaseMode, _ int) (func() error, bool, error) {
	return nil, false, &os.PathError{Op: "lock", Path: path, Err: errors.ErrUnsupported}
}
