package bundle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	platformfs "cpx/internal/platform"
)

const distLeaseName = "dist.lock"

func distributionPath(ctx context.Context, root, target, profile string) (_ string, release func() error, resultErr error) {
	state, err := filepath.Abs(filepath.Join(root, ".cpx"))
	if err != nil {
		return "", nil, err
	}
	if err := makeBundleDirectory(state); err != nil {
		return "", nil, err
	}
	unlock, err := platformfs.LeaseFile(ctx, filepath.Join(state, distLeaseName), platformfs.SharedLease)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, unlock())
		}
	}()
	base := state
	for _, name := range []string{"dist", target, profile} {
		base = filepath.Join(base, name)
		if err := makeBundleDirectory(base); err != nil {
			return "", nil, err
		}
	}
	if entry, err := os.Lstat(filepath.Join(base, "bundle.json")); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return "", nil, err
		}
		// A file is the marker of the old flat layout. The new layout may
		// legitimately contain an application directory named bundle.json.
		if entry.Mode().Type() != os.ModeDir {
			return "", nil, fmt.Errorf("bundle profile directory %s overlaps an existing distribution; run cpx clean --dist", base)
		}
	}
	return base, unlock, nil
}

// CleanDist removes this workspace's distributions. An active publisher or
// consumer reports contention without changing the published tree.
func CleanDist(ctx context.Context, root string) (busy bool, resultErr error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	state, err := filepath.Abs(filepath.Join(root, ".cpx"))
	if err != nil {
		return false, err
	}
	if exists, err := bundleDirectoryExists(state); err != nil || !exists {
		return false, err
	}
	dist := filepath.Join(state, "dist")
	if exists, err := bundleDirectoryExists(dist); err != nil || !exists {
		return false, err
	}
	unlock, acquired, err := platformfs.TryLeaseFile(filepath.Join(state, distLeaseName), platformfs.ExclusiveLease)
	if err != nil || !acquired {
		return err == nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, unlock()) }()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if exists, err := bundleDirectoryExists(dist); err != nil || !exists {
		return false, err
	}
	return false, platformfs.RemoveAll(dist)
}

func makeBundleDirectory(name string) error {
	if err := os.Mkdir(name, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if exists, err := bundleDirectoryExists(name); err != nil || !exists {
		if err != nil {
			return err
		}
		return &os.PathError{Op: "stat bundle directory", Path: name, Err: os.ErrNotExist}
	}
	return nil
}

func bundleDirectoryExists(name string) (bool, error) {
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode().Type() != os.ModeDir {
		return false, fmt.Errorf("expected an ordinary bundle directory at %s", name)
	}
	return true, nil
}
