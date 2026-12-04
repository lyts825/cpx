//go:build !windows

package platform

// ShortProcessPath returns a spelling suitable for a native process launch.
func ShortProcessPath(path, _ string) (string, func() error, error) {
	return path, nil, nil
}
