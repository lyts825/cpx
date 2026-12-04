//go:build !windows

package platform

import "path/filepath"

// CanonicalPath returns the real path to an existing filesystem entry.
func CanonicalPath(name string) (string, error) {
	return filepath.EvalSymlinks(name)
}
