#pragma once

#include <cpx/diag.h>
#include <string>
#include <string_view>

namespace cpx::diag {

enum class format { text, json };

class diagnostic {
    cpx_diag_level level_;
    std::string code_, detail_, hint_;
    format format_ = format::text;
public:
    diagnostic(cpx_diag_level level, std::string_view code) : level_(level), code_(code) {}
    diagnostic& message(std::string_view text) { detail_ = text; return *this; }
    diagnostic& hint(std::string_view text) { hint_ = text; return *this; }
    diagnostic& output(format mode) { format_ = mode; return *this; }
    diagnostic& json() { return output(format::json); }
    bool emit(FILE* out = stderr) const {
        return cpx_diag_write(out, format_ == format::json ? CPX_DIAG_JSON : CPX_DIAG_TEXT, level_,
                              code_.data(), code_.size(), detail_.data(), detail_.size(),
                              hint_.data(), hint_.size()) == 0;
    }
    // Returning from main preserves automatic cleanup and transaction rollback.
    [[nodiscard]] int exit(int status = 1) const { emit(); return status; }
};

inline diagnostic error(std::string_view code) { return {CPX_DIAG_ERROR, code}; }
inline diagnostic warning(std::string_view code) { return {CPX_DIAG_WARNING, code}; }
inline diagnostic note(std::string_view code) { return {CPX_DIAG_NOTE, code}; }

} // namespace cpx::diag
