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
	mode := platform.ExclusiveLease
	if readOnly {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return func() {}, nil
		} else if err != nil {
			return nil, err
		}
		flags = os.O_RDONLY
		mode = platform.SharedLease
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	release, err := platform.LeaseFileWithFlags(ctx, path, mode, flags)
	if err != nil {
		return nil, fmt.Errorf("WORKSPACE_BUSY: %s: %w", path, err)
	}
	return func() { _ = release() }, nil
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
		return fmt.Errorf("WORKSPACE_TRANSACTION_PENDING: run cpx build --lock-only to recover the interrupted dependency update")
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
	conflict := fmt.Errorf("WORKSPACE_TRANSACTION_CONFLICT: %s or cpx.lock changed after the interrupted update; preserve %s and review the current files", manifestName, path)
	if !(manifestBefore || manifestAfter) || !(lockBefore || lockAfter) {
		return conflict
	}
	if rollback || !manifestAfter || !lockAfter {
		if !manifestBefore {
			if err := restorePublishedFile(manifestPath, record.AfterManifest, record.BeforeManifest, conflict); err != nil {
				return err
			}
		}
		if !lockBefore {
			if err := restorePublishedFile(lockPath, record.AfterLock, record.BeforeLock, conflict); err != nil {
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
	lockPath := filepath.Join(root, "cpx.lock")
	if err := unchangedFiles(manifestPath, lockPath, edit.before, beforeLock); err != nil {
		return errors.Join(err, platform.Remove(path))
	}
	if err := atomicWrite(manifestPath, edit.after); err != nil {
		return errors.Join(err, recoverTransaction(root, false, true))
	}
	if err := unchangedFiles(manifestPath, lockPath, edit.after, beforeLock); err != nil {
		return errors.Join(err, recoverTransaction(root, false, true))
	}
	if err := atomicWrite(lockPath, afterLock); err != nil {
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
	return unchangedFiles(filepath.Join(root, "cpx.toml"), filepath.Join(root, "cpx.lock"), beforeManifest, beforeLock)
}

func unchangedFiles(manifestPath, lockPath string, beforeManifest, beforeLock []byte) error {
	manifest, err := readOptional(manifestPath)
	if err != nil {
		return err
	}
	lock, err := readOptional(lockPath)
	if err != nil {
		return err
	}
	if !equalContent(manifest, beforeManifest) || !equalContent(lock, beforeLock) {
		return errWorkspaceChanged
	}
	return nil
}

// Concurrent builds of the same inputs may independently arrive at the same
// lock. An intervening edit or a different lock always wins over this build.
func deferredBuildLock(w *workspace, manifest, before, after []byte, register func() error) BuildCommit {
	return func(activate func() error) error {
		release, err := lockWorkspace(w.root, false)
		if err != nil {
			return err
		}
		defer release()
		if err := checkTransaction(w.root, true); err != nil {
			return err
		}
		path := filepath.Join(w.root, "cpx.lock")
		current, err := readOptional(path)
		if err != nil {
			return err
		}
		if !equalContent(current, before) && !equalContent(current, after) {
			return errWorkspaceChanged
		}
		if err := register(); err != nil {
			return err
		}
		if err := unchanged(w.root, manifest, current); err != nil {
			return err
		}
		if err := confirmWorkspaceInputs(w, manifest, nil); err != nil {
			return err
		}
		write := !equalContent(current, after)
		if write {
			if err := atomicWrite(path, after); err != nil {
				return err
			}
		}
		if activate == nil {
			return nil
		}
		if err := activate(); err != nil {
			if !write {
				return err
			}
			return errors.Join(err, restorePublishedFile(path, after, current, errWorkspaceChanged))
		}
		return nil
	}
}

func restorePublishedFile(path string, published, previous []byte, conflict error) error {
	actual, err := readOptional(path)
	if err != nil {
		return err
	}
	if !equalContent(actual, published) {
		return conflict
	}
	if previous == nil {
		return platform.Remove(path)
	}
	return atomicWrite(path, previous)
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
