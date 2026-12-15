#pragma once

#include <errno.h>
#include <stdio.h>
#include <string.h>
#include <sys/stat.h>
#ifdef __wasi__
#include <cpx/detail/slots.h>
#elif defined(_WIN32)
#ifndef NOMINMAX
#define NOMINMAX
#endif
#include <windows.h>
#endif

enum { CPX_FS_NONE, CPX_FS_READ, CPX_FS_WRITE, CPX_FS_MANAGE };
enum { CPX_FS_PATH_CAP = 4096 };

typedef struct cpx_directory {
    char root[CPX_FS_PATH_CAP];
    int level;
} cpx_directory;

#ifdef _WIN32
static inline int cpx_fs_wide(const char *path, wchar_t *wide) {
    if (MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, path, -1, wide, CPX_FS_PATH_CAP)) return 1;
    errno = EINVAL;
    return 0;
}

static inline int cpx_fs_device(const char *component) {
    size_t n = strcspn(component, "./");
    while (n && component[n-1] == ' ') --n;
    if (n == 3) return !_strnicmp(component, "CON", 3) || !_strnicmp(component, "AUX", 3)
        || !_strnicmp(component, "PRN", 3) || !_strnicmp(component, "NUL", 3);
    if (n == 4 && component[3] >= '0' && component[3] <= '9')
        return !_strnicmp(component, "COM", 3) || !_strnicmp(component, "LPT", 3);
    return (n == 6 && !_strnicmp(component, "CONIN$", 6))
        || (n == 7 && !_strnicmp(component, "CONOUT$", 7));
}
#endif

static inline int cpx_fs_is_dir(const char *path) {
#ifdef _WIN32
    wchar_t wide[CPX_FS_PATH_CAP];
    if (!cpx_fs_wide(path, wide)) return 0;
    DWORD a = GetFileAttributesW(wide);
    return a != INVALID_FILE_ATTRIBUTES && (a & FILE_ATTRIBUTE_DIRECTORY) != 0;
#else
    struct stat st;
    return stat(path, &st) == 0 && S_ISDIR(st.st_mode);
#endif
}

// A native root is explicit. On WASI only the runtime's preopened slot exists.
static inline cpx_directory cpx_fs_dir(const char *slot, const char *native_root, int native_level) {
    cpx_directory d = {{0}, CPX_FS_NONE};
    if (!slot || !*slot || strlen(slot) > 63 ||
        strspn(slot, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_-") != strlen(slot)) return d;
#ifdef __wasi__
    (void)native_root;
    (void)native_level;
    d.level = cpx_fs_declared(slot);
    d.root[0] = '/';
    strcpy(d.root + 1, slot);
#else
    if (!native_root || !*native_root || strlen(native_root) >= sizeof(d.root)
        || native_level < CPX_FS_READ || native_level > CPX_FS_MANAGE) return d;
    strcpy(d.root, native_root);
    d.level = native_level;
#endif
    if (!d.level || !cpx_fs_is_dir(d.root)) d.level = CPX_FS_NONE;
    return d;
}

static inline int cpx_fs_available(const cpx_directory *dir) {
    return dir && dir->level && cpx_fs_is_dir(dir->root);
}

// Reject path escapes and existing native links. Native directories should be
// trusted by the caller. Only the VM enforces isolation against concurrent edits.
static inline int cpx_fs_resolve(const cpx_directory *dir, const char *relative, int need,
                                 char output[CPX_FS_PATH_CAP]) {
    if (!dir || !dir->level || dir->level < need) return EACCES;
    if (!relative || !*relative || strpbrk(relative, "\\:<>\"|*?")) return EINVAL;
    size_t used = strlen(dir->root);
    if (used + strlen(relative) + 2 > CPX_FS_PATH_CAP) return ENAMETOOLONG;
    memcpy(output, dir->root, used);
    for (const char *p = relative; ;) {
        size_t n = strcspn(p, "/");
        if (!n || p[n-1] == '.' || p[n-1] == ' ') return EINVAL;
        for (size_t i = 0; i < n; ++i) if ((unsigned char)p[i] < 32) return EINVAL;
        output[used++] = '/';
        memcpy(output + used, p, n);
        used += n;
        output[used] = 0;
#ifdef _WIN32
        if (cpx_fs_device(p)) return EINVAL;
        wchar_t wide[CPX_FS_PATH_CAP];
        if (!cpx_fs_wide(output, wide)) return EINVAL;
        DWORD attr = GetFileAttributesW(wide);
        if (attr != INVALID_FILE_ATTRIBUTES && (attr & FILE_ATTRIBUTE_REPARSE_POINT)) return EACCES;
#elif !defined(__wasi__)
        struct stat st;
        if (lstat(output, &st) == 0 && !S_ISREG(st.st_mode) && !S_ISDIR(st.st_mode)) return EACCES;
#endif
        if (p[n] == 0) return 0;
        p += n + 1;
    }
}

static inline FILE *cpx_fs_file(const cpx_directory *dir, const char *relative, int write) {
    char path[CPX_FS_PATH_CAP];
    int rc = cpx_fs_resolve(dir, relative, write ? CPX_FS_WRITE : CPX_FS_READ, path);
    if (rc) { errno = rc; return NULL; }
#ifdef _WIN32
    wchar_t wide[CPX_FS_PATH_CAP];
    if (!cpx_fs_wide(path, wide)) return NULL;
    return _wfopen(wide, write ? L"wb" : L"rb");
#else
    return fopen(path, write ? "wb" : "rb");
#endif
}
