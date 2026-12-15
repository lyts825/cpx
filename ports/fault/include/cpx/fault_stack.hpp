#pragma once

#include <cpx/fault_native.hpp>

#if __has_include(<stacktrace>) && (__cplusplus > 202002L || (defined(_MSVC_LANG) && _MSVC_LANG > 202002L))
#include <stacktrace>
#endif

#if CPX_FAULT_HAS_EXCEPTIONS && defined(__cpp_lib_stacktrace) && __cpp_lib_stacktrace >= 202011L
#define CPX_FAULT_HAS_STACKTRACE 1

namespace cpx::fault {

// Explicit opt-in. Symbolization may allocate and may require extra link flags.
// A missing or incomplete native stack must not replace the original failure.
template<class... E>
bool attach_stack(failure<E...>& error, std::size_t limit = 6) noexcept {
    if (!limit || error.policy() != mode::diagnostic || error.truncated()) return false;
    const auto room = max_entries - error.size();
    if (!room) return false;
    try {
        const auto frames = std::stacktrace::current(1, limit < room ? limit : room);
        for (const auto& frame : frames) {
            error.at({frame.source_file(), frame.description(), frame.source_line()});
            if (error.truncated()) return false;
        }
        return !frames.empty();
    } catch (...) {
        return false;
    }
}

} // namespace cpx::fault
#else
#define CPX_FAULT_HAS_STACKTRACE 0
#endif
