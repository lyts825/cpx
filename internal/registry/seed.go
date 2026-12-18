package registry

import (
	"fmt"
	"strings"
	"sync"
)

// enableBundledRegistry 用户未指定其他仓库时，允许使用与在线站点布局一致的内嵌稀疏快照。
// 通过首次访问时的一次性初始化，避免为不使用仓库的工程解包资源。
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
