#pragma once

#include <cpx/fault_outcome.hpp>

#if __has_include(<expected>) && (__cplusplus > 202002L || (defined(_MSVC_LANG) && _MSVC_LANG > 202002L))
#include <expected>
#endif

#if defined(__cpp_lib_expected) && __cpp_lib_expected >= 202202L
#define CPX_FAULT_HAS_EXPECTED 1

namespace cpx::fault {

template<class T, class... E>
std::expected<T, failure<E...>> to_expected(outcome<T, E...> value) {
    if (!value) return std::unexpected(std::move(value).error());
    if constexpr (std::is_void_v<T>) return {};
    else return std::expected<T, failure<E...>>(std::in_place, *std::move(value));
}

template<class T, class... E>
outcome<T, E...> from_expected(std::expected<T, failure<E...>> value) {
    if (!value) return std::move(value).error();
    if constexpr (std::is_void_v<T>) return {};
    else return *std::move(value);
}

template<class T, class E, std::enable_if_t<std::is_enum_v<E>, int> = 0>
outcome<T, E> from_expected(std::expected<T, E> value, mode m = mode::standard) {
    if (!value) return cpx::fail(value.error(), m);
    if constexpr (std::is_void_v<T>) return {};
    else return *std::move(value);
}

} // namespace cpx::fault
#else
#define CPX_FAULT_HAS_EXPECTED 0
#endif
