//go:build !windows

package platform

func executableProcessPath(path, root string) (string, func() error, error) {
	return ShortProcessPath(path, root)
}

// ShortProcessPath returns a spelling suitable for a native process launch.
func ShortProcessPath(path, _ string) (string, func() error, error) {
	return path, nil, nil
}
