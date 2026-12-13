#pragma once

#include <stddef.h>
#include <string.h>

typedef struct cpx_dependency {
    const char *name;
    const char *version;
    unsigned revision;
} cpx_dependency;

#ifdef __cplusplus
#define CPX_APP_DATA inline constexpr
#else
#define CPX_APP_DATA static
#endif
#include <cpx/detail/application.h>
#undef CPX_APP_DATA

static inline const char *cpx_app_name(void) { return CPX_APP_NAME; }
static inline const char *cpx_app_version(void) { return CPX_APP_VERSION; }
static inline const char *cpx_app_target(void) { return CPX_APP_TARGET; }
static inline const char *cpx_app_profile(void) { return CPX_APP_PROFILE; }
static inline int cpx_app_is_wasm(void) {
#ifdef __wasi__
    return 1;
#else
    return 0;
#endif
}

static inline const cpx_dependency *cpx_app_dependency(const char *name) {
    for (const cpx_dependency *p = cpx_app_dependencies; p->name; ++p)
        if (name && !strcmp(p->name, name)) return p;
    return NULL;
}

static inline int cpx_app_has_feature(const char *name) {
    for (const char *const *p = cpx_app_features; *p; ++p)
        if (name && !strcmp(*p, name)) return 1;
    return 0;
}
