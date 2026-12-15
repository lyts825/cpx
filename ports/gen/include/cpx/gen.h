#pragma once

#include <errno.h>
#include <stdio.h>
#include <string.h>

typedef struct cpx_gen_context {
    int argc;
    char **argv;
} cpx_gen_context;

static inline int cpx_gen_valid_name(const char *name) {
    if (!name || !*name || strpbrk(name, "\\:<>\"|*?")) return 0;
    for (const char *p = name;;) {
        size_t n = strcspn(p, "/");
        if (!n || p[n-1] == '.' || p[n-1] == ' ') return 0;
        for (size_t i = 0; i < n; ++i) if ((unsigned char)p[i] < 32) return 0;
        if (!p[n]) return 1;
        p += n + 1;
    }
}

// Match the complete argument passed for a declaration. Never construct an
// absolute host path or fall back to opening the caller's string directly.
static inline const char *cpx_gen_path(cpx_gen_context ctx, const char *name, int output) {
    if (!ctx.argv || !cpx_gen_valid_name(name)) { errno = EINVAL; return NULL; }
#ifdef __wasi__
    const char *prefix = output ? "/out/" : "/in/";
#else
    const char *prefix = output ? "" : "../input/";
#endif
    size_t n = strlen(prefix);
    for (int i = 1; i < ctx.argc; ++i) {
        const char *arg = ctx.argv[i];
        if (!arg) continue;
        size_t j = 0;
        while (arg[j]) {
            char c = arg[j];
#ifdef _WIN32
            if (c == '\\') c = '/';
#endif
            if (c != (j < n ? prefix[j] : name[j-n])) break;
            ++j;
        }
        if (!arg[j] && j >= n && !name[j-n]) return arg;
    }
    errno = ENOENT;
    return NULL;
}

static inline FILE *cpx_gen_input(cpx_gen_context ctx, const char *name) {
    const char *path = cpx_gen_path(ctx, name, 0);
    return path ? fopen(path, "rb") : NULL;
}

static inline FILE *cpx_gen_output(cpx_gen_context ctx, const char *name) {
    const char *path = cpx_gen_path(ctx, name, 1);
    return path ? fopen(path, "wb") : NULL;
}
