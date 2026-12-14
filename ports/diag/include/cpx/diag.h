#pragma once

#include <stdio.h>
#include <string.h>

typedef enum { CPX_DIAG_TEXT, CPX_DIAG_JSON } cpx_diag_format;
typedef enum { CPX_DIAG_ERROR, CPX_DIAG_WARNING, CPX_DIAG_NOTE } cpx_diag_level;

static inline void cpx_diag_quote(FILE *out, const char *s, size_t n) {
    fputc('"', out);
    for (size_t i = 0; i < n; ++i) {
        unsigned char c = (unsigned char)s[i];
        if (c == '\\' || c == '"') fputc('\\', out);
        if (c < 32) fprintf(out, "\\u%04x", (unsigned)c);
        else fputc(c, out);
    }
    fputc('"', out);
}

// Lengths are in UTF-8 bytes. Return zero on success, including for an error record.
static inline int cpx_diag_write(FILE *out, cpx_diag_format format, cpx_diag_level level,
                                 const char *code, size_t nc, const char *detail, size_t nd,
                                 const char *hint, size_t nh) {
    if (!out || !code || !nc || (!detail && nd) || (!hint && nh)) return -1;
    const char *label = level == CPX_DIAG_ERROR ? "error" : level == CPX_DIAG_WARNING ? "warning" : "note";
    if (format == CPX_DIAG_JSON) {
        fprintf(out, "{\"level\":\"%s\",\"code\":", label);
        cpx_diag_quote(out, code, nc);
        fputs(",\"detail\":", out);
        cpx_diag_quote(out, detail, nd);
        if (nh) {
            fputs(",\"hint\":", out);
            cpx_diag_quote(out, hint, nh);
        }
        fputc('}', out);
    } else {
        fprintf(out, "%s[", label);
        fwrite(code, 1, nc, out);
        fputs("] ", out);
        if (nd) fwrite(detail, 1, nd, out);
        if (nh) {
            fputs("\nhint: ", out);
            fwrite(hint, 1, nh, out);
        }
    }
    fputc('\n', out);
    return ferror(out) ? -1 : 0;
}

static inline int cpx_diag_emit(cpx_diag_format format, cpx_diag_level level,
                                const char *code, const char *detail, const char *hint) {
    return cpx_diag_write(stderr, format, level, code, code ? strlen(code) : 0,
                          detail, detail ? strlen(detail) : 0, hint, hint ? strlen(hint) : 0);
}
