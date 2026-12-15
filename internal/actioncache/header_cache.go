package actioncache

import (
	"context"
	"crypto/sha256"
	"sync"
)

// HeaderCache retains lexical results, never directory listings, opened
// files, dependency proofs, diagnostic failures or action success. Each build
// rereads its inputs and a lookup requires the digest of the actual bytes.
type HeaderCache struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]ppSource
	bytes   int
	hits    uint64
}

type headerCacheKey struct{}

func WithHeaderCache(ctx context.Context, cache *HeaderCache) context.Context {
	return context.WithValue(ctx, headerCacheKey{}, cache)
}

func SearchSnapshotFor(ctx context.Context) *SearchSnapshot {
	snapshot := NewSearchSnapshot()
	snapshot.headers, _ = ctx.Value(headerCacheKey{}).(*HeaderCache)
	return snapshot
}

func (h *HeaderCache) Stats() (entries int, reused uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.entries), h.hits
}

func (h *HeaderCache) scan(data []byte) ppSource {
	const maxBytes = 16 << 20
	if h == nil || len(data) > maxBytes/4 {
		return scanPreprocessor(string(data))
	}
	key := sha256.Sum256(data)
	h.mu.Lock()
	result, ok := h.entries[key]
	if ok {
		h.hits++
	}
	h.mu.Unlock()
	if ok {
		return result
	}
	result = scanPreprocessor(string(data))
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.entries[key]; !ok {
		if h.entries == nil || len(h.entries) >= 4096 || h.bytes+len(data) > maxBytes {
			h.entries = make(map[[sha256.Size]byte]ppSource)
			h.bytes = 0
		}
		h.entries[key] = result
		h.bytes += len(data)
	}
	return result
}
