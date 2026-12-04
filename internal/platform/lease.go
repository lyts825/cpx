package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

// LeaseMode selects shared use or exclusive mutation of a resource.
type LeaseMode bool

const (
	SharedLease    LeaseMode = false
	ExclusiveLease LeaseMode = true
	leaseInterval            = 40 * time.Millisecond
	cacheLeaseName           = "cache-operation.lock"
)

// LeaseCache holds a shared command lease until the caller releases it.
// Acquire it before taking leases on individual cache objects.
func LeaseCache(ctx context.Context, cacheDir string) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := cacheLeasePath(cacheDir)
	if err != nil {
		return nil, err
	}
	for {
		release, acquired, err := tryCacheOperation(path, SharedLease)
		if err != nil || acquired {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(leaseInterval):
		}
	}
}

// TryCollectCache takes an exclusive command lease if there are no other
// users. Hold the lease for the entire collection, including its subprunes.
func TryCollectCache(cacheDir string) (release func() error, acquired bool, err error) {
	path, err := cacheLeasePath(cacheDir)
	if err != nil {
		return nil, false, err
	}
	return tryCacheOperation(path, ExclusiveLease)
}

func tryCacheOperation(lockPath string, mode LeaseMode) (func() error, bool, error) {
	// A short directory lease protects admission while purge replaces the
	// old lock file. Keep that file lease for the whole cache operation.
	admit, acquired, err := tryDirectoryLease(filepath.Dir(lockPath), true)
	if err != nil || !acquired {
		return nil, false, err
	}
	release, acquired, err := TryLeaseFile(lockPath, mode)
	if err := errors.Join(err, admit()); err != nil {
		if release != nil {
			err = errors.Join(err, release())
		}
		return nil, false, err
	}
	return release, acquired, nil
}

func cacheLeasePath(cacheDir string) (string, error) {
	if cacheDir == "" {
		return "", errors.New("cache directory is empty")
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(cacheDir, cacheLeaseName), nil
}

// LeaseFile waits for a lease or context cancellation. The parent must exist.
// Keep the lock file at the same path while other processes may be using it.
func LeaseFile(ctx context.Context, path string, mode LeaseMode) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lock, err := fileLease(path)
	if err != nil {
		return nil, err
	}
	acquire := lock.TryRLockContext
	if mode == ExclusiveLease {
		acquire = lock.TryLockContext
	}
	acquired, err := acquire(ctx, leaseInterval)
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	if !acquired {
		return nil, fmt.Errorf("could not acquire lock %s", path)
	}
	return lock.Close, nil
}

// TryLeaseFile attempts a lease once, reporting contention separately from
// errors. It uses the same stable lock file as LeaseFile.
func TryLeaseFile(path string, mode LeaseMode) (release func() error, acquired bool, err error) {
	lock, err := fileLease(path)
	if err != nil {
		return nil, false, err
	}
	acquire := lock.TryRLock
	if mode == ExclusiveLease {
		acquire = lock.TryLock
	}
	acquired, err = acquire()
	if err != nil {
		return nil, false, fmt.Errorf("lock %s: %w", path, err)
	}
	if !acquired {
		return nil, false, nil
	}
	return lock.Close, true, nil
}

func fileLease(path string) (*flock.Flock, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected a regular lock file at %s", path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return flock.New(path), nil
}
