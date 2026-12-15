#pragma once

#include <stddef.h>
#include <string.h>

typedef struct cpx_asset {
    const char *name;
    const unsigned char *data;
    size_t size;
    size_t stored_size;
    const char *sha256;
    int compressed;
} cpx_asset;

#ifdef __cplusplus
#define CPX_ASSET_DATA inline constexpr
#else
#define CPX_ASSET_DATA static const
#endif
#include <cpx/detail/assets.h>
#undef CPX_ASSET_DATA

#ifdef CPX_ASSET_ZSTD
#include <zstd.h>
#endif

static inline size_t cpx_embed_count(void) {
    return sizeof(cpx_asset_index) / sizeof(cpx_asset_index[0]) - 1;
}

static inline const cpx_asset *cpx_embed_find(const char *name) {
    for (const cpx_asset *a = cpx_asset_index; a->name; ++a)
        if (name && !strcmp(name, a->name)) return a;
    return NULL;
}

// Caller owns the output buffer. The stored bytes always remain read-only.
static inline int cpx_embed_read(const cpx_asset *a, void *output, size_t capacity) {
    if (!a || capacity < a->size || (!output && a->size)) return 0;
    if (!a->size) return 1;
#ifdef CPX_ASSET_ZSTD
    if (a->compressed) {
        size_t n = ZSTD_decompress(output, capacity, a->data, a->stored_size);
        return !ZSTD_isError(n) && n == a->size;
    }
#endif
    if (a->compressed || a->size != a->stored_size) return 0;
    memcpy(output, a->data, a->size);
    return 1;
}
