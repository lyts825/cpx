// Package platform contains filesystem and host operations shared by cpx.
package platform

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// WriteFile atomically writes data through a temporary file next to path.
func WriteFile(path string, data []byte, mode fs.FileMode) error {
	return AtomicWrite(path, mode, func(out io.Writer) error {
		_, err := out.Write(data)
		return err
	})
}

// AtomicWrite publishes a complete file only after write and the file sync
// succeed. The temporary file and destination share a parent and volume.
func AtomicWrite(path string, mode fs.FileMode, write func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeStagedFile(path, mode, write, Rename)
}

// CreateFile publishes a complete new file without replacing an existing
// path. created remains true if synchronizing the parent fails after publication.
func CreateFile(path string, data []byte, mode fs.FileMode) (created bool, err error) {
	err = writeStagedFile(path, mode, func(out io.Writer) error {
		_, err := out.Write(data)
		return err
	}, func(from, to string) error {
		created, err = PublishNewFile(from, to)
		return err
	})
	return created, err
}

// PublishNewFile publishes a completed file without replacing the destination.
// The caller must sync and close the file before publication.
func PublishNewFile(stage, dest string) (published bool, err error) {
	if err := retryFileOperation(func() error { return publishNewFile(stage, dest) }); err != nil {
		return false, err
	}
	return true, syncDirectory(filepath.Dir(dest))
}

func writeStagedFile(path string, mode fs.FileMode, write func(io.Writer) error, publish func(string, string) error) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".cpx-write-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer func() {
		_ = file.Close()
		_ = retryFileOperation(func() error { return os.Remove(temp) })
	}()
	if err := write(file); err != nil {
		return err
	}
	if err := file.Chmod(mode); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return publish(temp, path)
}

// Rename publishes a file or directory by renaming it on the same volume.
// An error synchronizing the parents may be returned after a successful move.
func Rename(from, to string) error {
	if err := rename(from, to); err != nil {
		return err
	}
	return syncRename(from, to)
}

func rename(from, to string) error {
	return retryFileOperation(func() error { return renameFile(from, to) })
}

func syncRename(from, to string) error {
	sourceDir, destinationDir := filepath.Dir(from), filepath.Dir(to)
	if sourceDir == destinationDir {
		return syncDirectory(destinationDir)
	}
	return errors.Join(syncDirectory(destinationDir), syncDirectory(sourceDir))
}

// Remove removes a file or empty directory and synchronizes its parent.
func Remove(path string) error {
	if err := retryFileOperation(func() error { return os.Remove(path) }); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

// RemoveAll removes a tree, retrying transient sharing conflicts on Windows.
func RemoveAll(path string) error {
	return retryFileOperation(func() error { return os.RemoveAll(path) })
}

// RecoverDirectory restores the previous directory when a publisher stopped
// between the two renames. Callers serialize publication and recovery.
func RecoverDirectory(dest, backup string) (bool, error) {
	hasDest, err := DirectoryExists(dest)
	if err != nil {
		return false, err
	}
	hasBackup, err := DirectoryExists(backup)
	if err != nil || !hasBackup {
		return hasDest, err
	}
	if hasDest {
		return true, RemoveAll(backup)
	}
	return true, Rename(backup, dest)
}

// PublishNewDirectory publishes a verified directory under the caller's
// per-destination lock. The destination must have been checked to be absent.
func PublishNewDirectory(stage, dest string) error {
	if err := syncDirectory(stage); err != nil {
		return err
	}
	if err := publishDirectoryStage(stage, dest); err != nil {
		return err
	}
	return syncRename(stage, dest)
}

// PublishDirectory installs a verified stage. A failed move keeps or restores
// the previous directory. RecoverDirectory must run first under the same lock.
func PublishDirectory(stage, dest, backup string, hasDest bool) error {
	return PublishDirectoryAnd(stage, dest, backup, hasDest, nil)
}

// PublishDirectoryAnd retains the backup until the caller's final publication
// succeeds. The caller must hold the same destination lock throughout.
func PublishDirectoryAnd(stage, dest, backup string, hasDest bool, commit func() error) error {
	restore := func(err error) error {
		if hasDest {
			if recoverErr := Rename(backup, dest); recoverErr != nil {
				return errors.Join(err, fmt.Errorf("restore previous directory from %s: %w", backup, recoverErr))
			}
		}
		return err
	}
	if err := syncDirectory(stage); err != nil {
		return err
	}
	if hasDest {
		if err := rename(dest, backup); err != nil {
			return err
		}
		if err := syncRename(dest, backup); err != nil {
			return restore(err)
		}
	}
	if err := publishDirectoryStage(stage, dest); err != nil {
		return restore(err)
	}
	revert := func(err error) error {
		if revertErr := rename(dest, stage); revertErr != nil {
			return errors.Join(err, fmt.Errorf("revert published directory %s: %w", dest, revertErr))
		}
		return restore(errors.Join(err, syncRename(dest, stage)))
	}
	if err := syncRename(stage, dest); err != nil {
		return revert(err)
	}
	if commit != nil {
		if err := commit(); err != nil {
			return revert(err)
		}
	}
	// A reader can hold the previous directory open on Windows. The next
	// publisher can resume cleanup while the newly published output is usable.
	_ = RemoveAll(backup)
	return nil
}

// DirectoryExists reports whether path names a directory directly.
func DirectoryExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("expected a local directory at %s", path)
	}
	return true, nil
}

func retryFileOperation(operation func() error) error {
	const maxRetries = 6
	for attempt := 0; ; attempt++ {
		err := operation()
		if err == nil || attempt == maxRetries || !retryableFileError(err) {
			return err
		}
		time.Sleep(15 * time.Millisecond << attempt)
	}
}
