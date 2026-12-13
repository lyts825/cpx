package registry

import (
	"fmt"
	"strings"
	"sync"
)

// A release snapshot has the same sparse layout as the network site. It is
// selected only when the user hasn't configured any other registry. Do not
// extract it for projects that never access a registry.
func (s *Store) enableBundledRegistry() {
	if embeddedRegistry == "" || s.local != "" || len(s.config.Registries) > 0 || s.config.defaultRegistry != "" && s.config.defaultRegistry != officialRegistryName {
		return
	}
	s.config.builtInRegistry = officialRegistryName
	s.seed = sync.OnceValues(func() (*Store, error) {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		dir, err := importMirrorReader(s.cache, strings.NewReader(embeddedRegistry), int64(len(embeddedRegistry)))
		if err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: bundled registry: %w", err)
		}
		return &Store{cache: s.cache, local: dir, ctx: s.ctx, config: s.config, revocations: s.revocations}, nil
	})
}
