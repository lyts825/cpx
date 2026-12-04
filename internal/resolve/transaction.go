package resolve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cpx/internal/platform"

	"github.com/gofrs/flock"
)

const journalName = "resolve-transaction.json"

var errWorkspaceChanged = errors.New("WORKSPACE_CHANGED: resolution inputs or cpx.lock changed during resolution")

func lockWorkspace(root string, readOnly bool) (func(), error) {
	dir := filepath.Join(root, ".cpx")
	if !readOnly {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	path := filepath.Join(dir, "resolve.lock")
	flags := os.O_CREATE | os.O_RDWR
	if readOnly {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return func() {}, nil
		} else if err != nil {
			return nil, err
		}
		flags = os.O_RDONLY
	}
	lock := flock.New(path, flock.SetFlag(flags))
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	acquire := lock.TryLockContext
	if readOnly {
		acquire = lock.TryRLockContext
	}
	ok, err := acquire(ctx, 35*time.Millisecond)
	if err != nil || !ok {
		if err == nil {
			err = errors.New("lock could not be acquired")
		}
		_ = lock.Close()
		return nil, fmt.Errorf("WORKSPACE_BUSY: %s: %w", path, err)
	}
	return func() { _ = lock.Close() }, nil
}

type journal struct {
	BeforeManifest []byte
	BeforeLock     []byte
	AfterManifest  []byte
	AfterLock      []byte
	ManifestPath   string `json:",omitempty"`
}

func checkTransaction(root string, readOnly bool) error {
	return recoverTransaction(root, readOnly, false)
}

func recoverTransaction(root string, readOnly, rollback bool) error {
	path := filepath.Join(root, ".cpx", journalName)
	data, err := readOptional(path)
	if err != nil || data == nil {
		return err
	}
	if readOnly {
		return fmt.Errorf("WORKSPACE_TRANSACTION_PENDING: run cpx resolve to recover the interrupted dependency update")
	}
	var record journal
	if err := json.Unmarshal(data, &record); err != nil {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s: %w", path, err)
	}
	if len(record.BeforeManifest) == 0 || len(record.AfterManifest) == 0 || len(record.AfterLock) == 0 {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s lacks the expected manifest or lock bytes", path)
	}
	manifestName := record.ManifestPath
	if manifestName == "" {
		manifestName = "cpx.toml"
	}
	manifestPath, err := checkedEditPath(root, manifestName)
	if err != nil {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s: %w", path, err)
	}
	lockPath := filepath.Join(root, "cpx.lock")
	manifest, err := readOptional(manifestPath)
	if err != nil {
		return err
	}
	lock, err := readOptional(lockPath)
	if err != nil {
		return err
	}
	manifestBefore := equalContent(manifest, record.BeforeManifest)
	manifestAfter := equalContent(manifest, record.AfterManifest)
	lockBefore := equalContent(lock, record.BeforeLock)
	lockAfter := equalContent(lock, record.AfterLock)
	if !(manifestBefore || manifestAfter) || !(lockBefore || lockAfter) {
		return fmt.Errorf("WORKSPACE_TRANSACTION_CONFLICT: %s or cpx.lock changed after the interrupted update; preserve %s and review the current files", manifestName, path)
	}
	if rollback || !manifestAfter || !lockAfter {
		if !manifestBefore {
			if err := atomicWrite(manifestPath, record.BeforeManifest); err != nil {
				return err
			}
		}
		if !lockBefore {
			if record.BeforeLock == nil {
				if err := platform.Remove(lockPath); err != nil {
					return err
				}
			} else if err := atomicWrite(lockPath, record.BeforeLock); err != nil {
				return err
			}
		}
	}
	return platform.Remove(path)
}

func commitBoth(root string, edit *manifestEdit, beforeLock, afterLock []byte) error {
	manifestPath, err := checkedEditPath(root, edit.path)
	if err != nil {
		return err
	}
	data, err := json.Marshal(journal{
		ManifestPath: edit.path, BeforeManifest: edit.before, BeforeLock: beforeLock,
		AfterManifest: edit.after, AfterLock: afterLock,
	})
	if err != nil {
		return err
	}
	path := filepath.Join(root, ".cpx", journalName)
	if err := atomicWrite(path, data); err != nil {
		return err
	}
	if err := atomicWrite(manifestPath, edit.after); err != nil {
		return errors.Join(err, recoverTransaction(root, false, true))
	}
	if err := atomicWrite(filepath.Join(root, "cpx.lock"), afterLock); err != nil {
		return errors.Join(err, recoverTransaction(root, false, true))
	}
	return platform.Remove(path)
}

func checkedEditPath(root, name string) (string, error) {
	local := filepath.FromSlash(name)
	if !fs.ValidPath(name) || !filepath.IsLocal(local) || filepath.Base(local) != "cpx.toml" || strings.ContainsAny(name, "\\:") {
		return "", fmt.Errorf("MANIFEST_INVALID: editable member manifest must be inside the workspace: %q", name)
	}
	destination := filepath.Join(root, local)
	dir, err := filepath.EvalSymlinks(filepath.Dir(destination))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return destination, nil
		}
		return "", err
	}
	actualRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	relativeDir, err := filepath.Rel(actualRoot, dir)
	if err != nil || relativeDir != filepath.Dir(local) {
		return "", fmt.Errorf("MANIFEST_INVALID: member manifest directory changed: %q", name)
	}
	info, err := os.Lstat(destination)
	if errors.Is(err, os.ErrNotExist) {
		return destination, nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("MANIFEST_INVALID: editable member manifest is not a regular file: %q", name)
	}
	return destination, nil
}

func unchanged(root string, beforeManifest, beforeLock []byte) error {
	manifest, err := readOptional(filepath.Join(root, "cpx.toml"))
	if err != nil {
		return err
	}
	lock, err := readOptional(filepath.Join(root, "cpx.lock"))
	if err != nil {
		return err
	}
	if !equalContent(manifest, beforeManifest) || !equalContent(lock, beforeLock) {
		return errWorkspaceChanged
	}
	return nil
}

func equalContent(a, b []byte) bool {
	return (a == nil) == (b == nil) && bytes.Equal(a, b)
}

func readOptional(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

func atomicWrite(path string, data []byte) error {
	if filepath.Base(path) == journalName {
		return platform.WriteFile(path, data, 0o600)
	}
	mode := os.FileMode(0o644)
	if old, err := os.Stat(path); err == nil {
		mode = old.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return platform.WriteFile(path, data, mode)
}
