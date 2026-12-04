package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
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
	return LeaseFileWithFlags(ctx, path, mode, os.O_RDONLY|os.O_CREATE)
}

// LeaseFileWithFlags lets callers require an existing file or write access.
// The flags select access and creation, as in os.OpenFile.
func LeaseFileWithFlags(ctx context.Context, path string, mode LeaseMode, flags int) (func() error, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, acquired, err := tryFileLease(path, mode, flags)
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

// TryLeaseFile attempts a lease once, reporting contention separately from
// errors. It uses the same stable lock file as LeaseFile.
func TryLeaseFile(path string, mode LeaseMode) (release func() error, acquired bool, err error) {
	return tryFileLease(path, mode, os.O_RDONLY|os.O_CREATE)
}

func tryFileLease(path string, mode LeaseMode, flags int) (func() error, bool, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("expected a regular lock file at %s", path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	release, acquired, err := tryLockFile(path, mode, flags)
	if acquired {
		release = sync.OnceValue(release)
	}
	return release, acquired, err
}
