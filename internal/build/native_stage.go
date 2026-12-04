package build

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"cpx/internal/platform"
)

type nativeStage struct {
	path    string
	once    sync.Once
	created bool
	err     error
}

func newNativeStage(work string) *nativeStage {
	var id [8]byte
	rand.Read(id[:])
	return &nativeStage{path: filepath.Join(work, "n-"+hex.EncodeToString(id[:]))}
}

func (s *nativeStage) prepare() error {
	s.once.Do(func() {
		s.err = makeBuildDirectory(filepath.Dir(s.path))
		if s.err == nil {
			s.err = os.Mkdir(s.path, 0o755)
			s.created = s.err == nil
		}
	})
	return s.err
}

func (s *nativeStage) close() error {
	if !s.created {
		return nil
	}
	if err := platform.RemoveAll(s.path); err != nil {
		return fmt.Errorf("clean native staging directory %s: %w", s.path, err)
	}
	s.created = false
	return nil
}
