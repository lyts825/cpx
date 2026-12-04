//go:build !windows

package platform

import (
	"errors"
	"os"
)

func renameFile(from, to string) error {
	return os.Rename(from, to)
}

func publishNewFile(from, to string) error {
	return os.Link(from, to)
}

func publishDirectoryStage(from, to string) error {
	return rename(from, to)
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func retryableFileError(error) bool {
	return false
}
