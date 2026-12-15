#pragma once

#include <cpx/fault_outcome.hpp>
#include <exception>
#include <system_error>

#if defined(__cpp_exceptions) || defined(_CPPUNWIND)
#define CPX_FAULT_HAS_EXCEPTIONS 1
#else
#define CPX_FAULT_HAS_EXCEPTIONS 0
#endif

namespace cpx::fault {

enum class exception_errc { allocation = 1, system, standard, unknown };
template<> struct domain<exception_errc> {
    static constexpr std::uint32_t id = 0x43505802;
    static constexpr std::string_view name = "cpx.exception";
};

inline outcome<void, exception_errc>
from_error_code(std::error_code ec, mode m = mode::standard) noexcept {
    if (!ec) return {};
    auto error = cpx::fail(exception_errc::system, ec.value(), m);
    if (m != mode::minimal) error.field("category", ec.category().name());
    return error;
}

} // namespace cpx::fault

#if CPX_FAULT_HAS_EXCEPTIONS
namespace cpx {

// Put a boundary around a call into an exception-enabled dependency.
// Keep allocation failures on the minimal path, even in diagnostic mode.
template<class F, class T = std::decay_t<std::invoke_result_t<F>>>
[[nodiscard]] outcome<T, fault::exception_errc>
capture(F&& call, fault::mode m = fault::mode::standard) noexcept {
    using code = fault::exception_errc;
    try {
        if constexpr (std::is_void_v<T>) {
            std::invoke(std::forward<F>(call));
            return {};
        } else {
            return std::invoke(std::forward<F>(call));
        }
    } catch (const std::bad_alloc&) {
        return fail(code::allocation, fault::mode::minimal);
    } catch (const std::system_error& e) {
        auto error = fail(code::system, e.code().value(), m);
        if (m != fault::mode::minimal)
            error.field("category", e.code().category().name()).context(e.what());
        return error;
    } catch (const std::exception& e) {
        auto error = fail(code::standard, m);
        if (m != fault::mode::minimal) error.context(e.what());
        return error;
    } catch (...) {
        return fail(code::unknown, m);
    }
}

inline outcome<void, fault::exception_errc>
capture(std::exception_ptr p, fault::mode m = fault::mode::standard) noexcept {
    return capture([&p] { if (p) std::rethrow_exception(p); }, m);
}

} // namespace cpx
#endif
