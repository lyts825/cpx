//go:build !windows

package platform

import "os"

func CreateReleaseDirectory(path string) error { return os.Mkdir(path, 0o700) }
