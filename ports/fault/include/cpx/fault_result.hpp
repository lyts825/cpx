#pragma once

#include <cpx/fault_outcome.hpp>
#include <cpx/result.hpp>

namespace cpx::fault {

template<> struct domain<cpx::errc> {
    static constexpr std::uint32_t id = 0x43505803;
    static constexpr std::string_view name = "cpx.core";
};

template<class T>
outcome<T, cpx::errc> from_result(cpx::result<T> value, mode m = mode::standard) {
    if (!value) {
        const auto e = value.error();
        return cpx::fail(e.code, e.native, m);
    }
    if constexpr (std::is_void_v<T>) return {};
    else return *std::move(value);
}

// Narrow only a single core domain. Never let errc::ok on a failure turn
// into a successful result<void> that might commit a transaction.
template<class T>
cpx::result<T> to_result(outcome<T, cpx::errc> value) {
    if (!value) {
        const auto code = *value.error().template get_if<cpx::errc>();
        return cpx::error{code == errc::ok ? errc::invalid_data : code, value.error().native()};
    }
    if constexpr (std::is_void_v<T>) return {};
    else return *std::move(value);
}

} // namespace cpx::fault
