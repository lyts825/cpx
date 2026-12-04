//go:build !windows && !darwin && !linux && !dragonfly && !freebsd && !netbsd && !openbsd

package platform

import "errors"

// TryDirectoryLease coordinates use of an existing directory.
func TryDirectoryLease(path string) (func() error, bool, error) {
	return tryDirectoryLease(path, false)
}

func tryDirectoryLease(string, bool) (func() error, bool, error) {
	return nil, false, errors.New("directory leases are unavailable on this host")
}
