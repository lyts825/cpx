package wasirun

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/tetratelabs/wazero"
)

// A program contains verified code, never a running guest. In particular it
// has no mounted directories, process environment, user memory or handles.
type program struct {
	rt       wazero.Runtime
	mod      wazero.CompiledModule
	shape    moduleShape
	manifest Manifest
}

func (p *program) close() error { return p.rt.Close(context.Background()) }

// PreparedModules hands the build's validation result to run/test within one
// command. Each runtime has exactly one owner. Unused programs (including
// skipped tests) are closed at command exit. The zero value is ready to use.
type PreparedModules struct {
	mu       sync.Mutex
	programs map[string]*program
	bytes    int
}

func (s *PreparedModules) take(hash string) *program {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.programs[hash]
	delete(s.programs, hash)
	return p
}

func (s *PreparedModules) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	for _, p := range s.programs {
		err = errors.Join(err, p.close())
	}
	s.programs = nil
	s.bytes = 0
	return err
}

// Bound retention independently of the number of tests in a workspace.
// Unretained modules take the same path as a standalone cpx-vm invocation.
func (s *PreparedModules) retain(p *program, size int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := p.manifest.SHA256
	if len(s.programs) >= 4 || s.bytes+size > 2<<20 || s.programs[key] != nil {
		return false
	}
	if s.programs == nil {
		s.programs = make(map[string]*program)
	}
	s.programs[key] = p
	s.bytes += size
	return true
}

// Describe and DescribeBytes never request native code, even if the eventual
// command chooses the compiler. A nil receiver keeps nothing for later.
func (s *PreparedModules) Describe(ctx context.Context, file string) (Manifest, error) {
	data, err := readFile(file, MaxModuleSize)
	if err != nil {
		return Manifest{}, err
	}
	return s.DescribeBytes(ctx, data)
}

func (s *PreparedModules) DescribeBytes(ctx context.Context, data []byte) (Manifest, error) {
	return s.describe(ctx, data, "")
}

func (s *PreparedModules) describe(ctx context.Context, data []byte, hash string) (Manifest, error) {
	p, err := prepare(ctx, data, hash)
	if err != nil {
		return Manifest{}, err
	}
	m := p.manifest
	if !s.retain(p, len(data)) {
		return m, p.close()
	}
	// The builder edits the descriptor. Keep the validation evidence private.
	m.Imports = slices.Clone(m.Imports)
	if m.Threads != nil {
		threads := *m.Threads
		m.Threads = &threads
	}
	return m, nil
}
