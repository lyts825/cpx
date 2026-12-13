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

type manifestChange struct {
	Path          string
	Before, After []byte
}

type journal struct {
	// Keep the one-manifest format for existing clients. Multiple edits
	// use only Manifests so an older reader cannot recover a partial set.
	Manifests      []manifestChange `json:",omitempty"`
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
		return fmt.Errorf("WORKSPACE_TRANSACTION_PENDING: run cpx lock to recover the interrupted dependency update")
	}
	var record journal
	if err := json.Unmarshal(data, &record); err != nil {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s: %w", path, err)
	}
	if len(record.AfterLock) == 0 {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s lacks the expected lock bytes", path)
	}
	if len(record.Manifests) == 0 {
		if record.ManifestPath == "" {
			record.ManifestPath = "cpx.toml"
		}
		record.Manifests = []manifestChange{{record.ManifestPath, record.BeforeManifest, record.AfterManifest}}
	} else if record.BeforeManifest != nil || record.AfterManifest != nil || record.ManifestPath != "" {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: ambiguous manifest records in %s", path)
	}
	// Check the complete set before rolling back any file. A concurrent
	// manual edit must be preserved even if another member is still pending.
	seen := map[string]bool{}
	files := make([]manifestChange, 0, len(record.Manifests)+1)
	for _, change := range record.Manifests {
		key := strings.ToLower(change.Path)
		if seen[key] || len(change.Before) == 0 || len(change.After) == 0 {
			return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: invalid or duplicate manifest %q", change.Path)
		}
		seen[key] = true
		name, err := checkedEditPath(root, change.Path)
		if err != nil {
			return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s: %w", path, err)
		}
		change.Path = name
		files = append(files, change)
	}
	files = append(files, manifestChange{filepath.Join(root, "cpx.lock"), record.BeforeLock, record.AfterLock})
	complete := true
	var restore []manifestChange
	for _, change := range files {
		actual, err := readOptional(change.Path)
		if err != nil {
			return err
		}
		before, after := equalContent(actual, change.Before), equalContent(actual, change.After)
		if !before && !after {
			return fmt.Errorf("WORKSPACE_TRANSACTION_CONFLICT: %s changed after the interrupted update; preserve %s and review the current files", change.Path, path)
		}
		if !after {
			complete = false
		}
		if !before {
			restore = append(restore, change)
		}
	}
	if rollback || !complete {
		for _, change := range restore {
			conflict := fmt.Errorf("WORKSPACE_TRANSACTION_CONFLICT: %s changed during recovery; preserve %s", change.Path, path)
			if err := restorePublishedFile(change.Path, change.After, change.Before, conflict); err != nil {
				return err
			}
		}
	}
	return platform.Remove(path)
}

func commitBoth(root string, edit *manifestEdit, beforeLock, afterLock []byte) error {
	edits := edit.all()
	if len(edits) == 0 {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: missing manifest edits")
	}
	record := journal{BeforeLock: beforeLock, AfterLock: afterLock}
	seen := map[string]bool{}
	for _, m := range edits {
		if _, err := checkedEditPath(root, m.path); err != nil {
			return err
		}
		key := strings.ToLower(m.path)
		if seen[key] {
			return fmt.Errorf("MANIFEST_INVALID: ambiguous member path %q", m.path)
		}
		seen[key] = true
		if len(edits) == 1 {
			record.ManifestPath, record.BeforeManifest, record.AfterManifest = m.path, m.before, m.after
		} else {
			record.Manifests = append(record.Manifests, manifestChange{m.path, m.before, m.after})
		}
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := filepath.Join(root, ".cpx", journalName)
	if err := atomicWrite(path, data); err != nil {
		return err
	}
	lockPath := filepath.Join(root, "cpx.lock")
	if err := requireContent(lockPath, beforeLock); err != nil {
		return errors.Join(err, platform.Remove(path))
	}
	if err := edit.checkUnchanged(root); err != nil {
		return errors.Join(err, platform.Remove(path))
	}
	abort := func(err error) error { return errors.Join(err, recoverTransaction(root, false, true)) }
	for i, m := range edits {
		file, err := checkedEditPath(root, m.path)
		if err == nil {
			err = requireContent(file, m.before)
		}
		if err != nil {
			if i == 0 {
				return errors.Join(err, platform.Remove(path))
			}
			return abort(err)
		}
		if err := atomicWrite(file, m.after); err != nil {
			return abort(err)
		}
	}
	for _, m := range edits {
		file, err := checkedEditPath(root, m.path)
		if err != nil {
			return abort(err)
		}
		if err := requireContent(file, m.after); err != nil {
			return abort(err)
		}
	}
	if err := requireContent(lockPath, beforeLock); err != nil {
		return abort(err)
	}
	if err := atomicWrite(lockPath, afterLock); err != nil {
		return abort(err)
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
	if err := requireContent(manifestPath, beforeManifest); err != nil {
		return err
	}
	return requireContent(lockPath, beforeLock)
}

func requireContent(path string, expected []byte) error {
	data, err := readOptional(path)
	if err != nil {
		return err
	}
	if !equalContent(data, expected) {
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
