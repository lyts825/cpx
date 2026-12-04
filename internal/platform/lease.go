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

type cacheLeaseKey struct{}

type cacheLease struct {
	path    string
	mode    LeaseMode
	release func() error
	mu      sync.Mutex
	users   int
	closed  bool
}

// LeaseCache holds a shared command lease until the caller releases it.
// Acquire it before taking leases on individual cache objects.
func LeaseCache(ctx context.Context, cacheDir string) (func() error, error) {
	_, release, err := LeaseCacheContext(ctx, cacheDir, SharedLease)
	return release, err
}

// LeaseCacheContext holds a cache lease and lets nested work in the returned
// context reuse it. The lock remains held until the outer lease and its
// existing nested uses have all been released.
func LeaseCacheContext(ctx context.Context, cacheDir string, mode LeaseMode) (context.Context, func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	path, err := cacheLeasePath(cacheDir)
	if err != nil {
		return nil, nil, err
	}
	if lease, ok := ctx.Value(cacheLeaseKey{}).(*cacheLease); ok {
		release, err := lease.borrow(path, mode)
		return ctx, release, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		release, acquired, err := tryCacheOperation(path, mode)
		if err != nil {
			return nil, nil, err
		}
		if acquired {
			ctx, release := withCacheLease(ctx, path, mode, release)
			return ctx, release, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(leaseInterval):
		}
	}
}

// TryCollectCache takes an exclusive command lease if there are no other
// users. Hold the lease for the entire collection, including its subprunes.
func TryCollectCache(cacheDir string) (release func() error, acquired bool, err error) {
	_, release, acquired, err = TryCollectCacheContext(context.Background(), cacheDir)
	return release, acquired, err
}

// TryCollectCacheContext makes a single attempt to acquire the cache lease
// required for collection and returns a context for the subprunes to use.
func TryCollectCacheContext(ctx context.Context, cacheDir string) (context.Context, func() error, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	path, err := cacheLeasePath(cacheDir)
	if err != nil {
		return nil, nil, false, err
	}
	if lease, ok := ctx.Value(cacheLeaseKey{}).(*cacheLease); ok {
		release, err := lease.borrow(path, ExclusiveLease)
		return ctx, release, err == nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, false, err
	}
	release, acquired, err := tryCacheOperation(path, ExclusiveLease)
	if !acquired || err != nil {
		return nil, nil, false, err
	}
	ctx, release = withCacheLease(ctx, path, ExclusiveLease, release)
	return ctx, release, true, nil
}

func withCacheLease(ctx context.Context, path string, mode LeaseMode, release func() error) (context.Context, func() error) {
	lease := &cacheLease{path: path, mode: mode, release: release, users: 1}
	return context.WithValue(ctx, cacheLeaseKey{}, lease), sync.OnceValue(func() error {
		lease.mu.Lock()
		defer lease.mu.Unlock()
		lease.closed = true
		return lease.releaseUser()
	})
}

func (l *cacheLease) borrow(path string, mode LeaseMode) (func() error, error) {
	if path != l.path {
		return nil, fmt.Errorf("cache %s is outside the lease for %s", filepath.Dir(path), filepath.Dir(l.path))
	}
	if mode == ExclusiveLease && l.mode != ExclusiveLease {
		return nil, fmt.Errorf("exclusive cache lease required for %s", filepath.Dir(path))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, fmt.Errorf("cache lease has been released for %s", filepath.Dir(path))
	}
	l.users++
	return sync.OnceValue(func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.releaseUser()
	}), nil
}

func (l *cacheLease) releaseUser() error {
	l.users--
	if l.users == 0 {
		return l.release()
	}
	return nil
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
	cacheDir, err := filepath.Abs(cacheDir)
	if err != nil {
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
