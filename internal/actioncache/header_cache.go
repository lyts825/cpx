package actioncache

import (
	"context"
	"crypto/sha256"
	"sync"
)

// HeaderCache 仅跨构建保留按内容摘要索引的预处理词法结果。每轮仍要重新读取文件，
// 目录列表、依赖证明、工具失败或构建成功状态都不能跨构建复用。
type HeaderCache struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]ppSource
	bytes   int
	hits    uint64
}

// headerCacheKey 是上下文中的私有键，避免与其他阶段的缓存设置冲突。
type headerCacheKey struct{}

// WithHeaderCache 把可共享的词法缓存传给后续构建，不延长单轮目录快照的生命周期。
func WithHeaderCache(ctx context.Context, cache *HeaderCache) context.Context {
	return context.WithValue(ctx, headerCacheKey{}, cache)
}

// SearchSnapshotFor 为本轮构建创建新的搜索快照，只从上下文继承按文件内容复用的词法缓存。
func SearchSnapshotFor(ctx context.Context) *SearchSnapshot {
	snapshot := NewSearchSnapshot()
	snapshot.headers, _ = ctx.Value(headerCacheKey{}).(*HeaderCache)
	return snapshot
}

// Stats 在同一把锁下读取现有条目数和累计命中次数，便于判断连续构建是否复用了扫描结果。
func (h *HeaderCache) Stats() (entries int, reused uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.entries), h.hits
}

// scan 按输入字节的摘要查找词法结果。大文件直接扫描，条目数或累计输入字节超限时重建映射。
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
	// 解析在锁外执行。其他协程可能已插入同一条目，重新加锁后只为首次插入累计大小。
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
