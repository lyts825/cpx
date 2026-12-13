package actioncache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"cpx/internal/platform"
)

// Session keeps the action cache leased while a build verifies deferred outputs,
// executes any misses, and publishes its view. It supports concurrent actions.
type Session struct {
	store
	mu      sync.RWMutex
	release func() error
	paths   sync.Map // normalized destination path -> *sync.Mutex
}

func OpenSession(ctx context.Context, cacheDir string) (*Session, error) {
	if cacheDir == "" {
		return nil, errors.New("action cache directory is required")
	}
	dir, err := filepath.Abs(cacheDir)
	if err != nil {
		return nil, err
	}
	s := store{dir}
	release, err := s.lease(ctx, platform.SharedLease)
	if err != nil {
		return nil, err
	}
	return &Session{store: s, release: release}, nil
}

func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.release == nil {
		return nil
	}
	err := s.release()
	s.release = nil
	return err
}

func (s *Session) Run(ctx context.Context, a Action) (Result, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.release == nil {
		return Result{}, errors.New("action cache session is closed")
	}
	if a.CacheDir != "" {
		dir, err := filepath.Abs(a.CacheDir)
		if err != nil {
			return Result{}, err
		}
		if pathID(dir) != pathID(s.dir) {
			return Result{}, fmt.Errorf("action cache %s does not match the active session %s", dir, s.dir)
		}
	}
	a.CacheDir, a.session = s.dir, s
	return runAction(ctx, a)
}

// Artifact names CAS content authenticated by an action in the active session.
// Its digest can identify a downstream input before any file is materialized.
type Artifact struct {
	session *Session
	entry   manifestEntry
}

func (a *Artifact) Name() string      { return a.entry.Name }
func (a *Artifact) Digest() string    { return a.entry.Digest }
func (a *Artifact) Mode() os.FileMode { return os.FileMode(a.entry.Mode) }

// ReadBounded authenticates a small artifact without materializing a second
// copy in the workspace. The caller sets a format-specific upper bound.
func (a *Artifact) ReadBounded(ctx context.Context, limit int64) ([]byte, error) {
	if a == nil || a.session == nil || limit <= 0 {
		return nil, errors.New("invalid action artifact read")
	}
	s := a.session
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.release == nil {
		return nil, errors.New("action cache session is closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := s.objectPath(a.Digest())
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("invalid action artifact or size exceeds %d", limit)
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit || bytesDigest(data) != a.Digest() {
		return nil, fmt.Errorf("INTEGRITY_FAILURE: changed action artifact %s", a.Name())
	}
	return data, nil
}

// Materialize writes a private copy of the authenticated artifact. The bytes
// are verified again when copied, so a cache edit cannot reach the destination.
func (a *Artifact) Materialize(ctx context.Context, dst string) error {
	if a == nil || a.session == nil {
		return errors.New("unverified action artifact")
	}
	s := a.session
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.release == nil {
		return errors.New("action cache session is closed")
	}
	absolute, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	return a.materialize(ctx, absolute)
}

func (a *Artifact) materialize(ctx context.Context, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s := a.session
	if under(filepath.Join(s.dir, "action-cas"), dst) {
		return fmt.Errorf("cannot materialize an action artifact inside the content store: %s", dst)
	}
	lock, _ := s.paths.LoadOrStore(pathID(dst), &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	source := s.objectPath(a.Digest())
	object, err := os.Lstat(source)
	if err != nil {
		return fmt.Errorf("materialize action artifact %s: %w", dst, err)
	}
	if !object.Mode().IsRegular() {
		return fmt.Errorf("cannot materialize non-file action artifact %s", source)
	}
	if info, err := os.Lstat(dst); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == a.Mode() && !os.SameFile(info, object) {
		if digest, err := fileDigest(dst); err == nil && digest == a.Digest() {
			return nil
		}
	}
	if err := copyFile(source, dst, a.Mode(), a.Digest()); err != nil {
		return fmt.Errorf("materialize action artifact %s: %w", dst, err)
	}
	return nil
}

func (a Action) inputDigest(input Input) (string, error) {
	if input.Artifact != nil && !a.materialized {
		return input.Artifact.Digest(), nil
	}
	return fileDigest(input.Path)
}

func (a *Action) prepareExecution(ctx context.Context, staged *actionStage) error {
	if err := staged.ensure(); err != nil {
		return err
	}
	if a.materialized {
		return nil
	}
	for _, input := range a.Inputs {
		if input.Artifact != nil {
			if err := input.Artifact.materialize(ctx, input.Path); err != nil {
				return err
			}
		}
	}
	a.materialized = true
	return nil
}

func (a Action) attachArtifacts(result *Result, manifest outputManifest) {
	if a.session == nil {
		return
	}
	result.Artifacts = make([]*Artifact, len(manifest.Outputs))
	for i, entry := range manifest.Outputs {
		result.Artifacts[i] = &Artifact{session: a.session, entry: entry}
	}
}
