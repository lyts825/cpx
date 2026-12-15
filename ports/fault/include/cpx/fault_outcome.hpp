#pragma once

#include <cpx/fault_error.hpp>
#include <cstdlib>
#include <functional>

namespace cpx {

template<class T, class... Errors> class outcome;

namespace fault::detail {
template<class T> inline constexpr bool is_failure = false;
template<class... E> inline constexpr bool is_failure<failure<E...>> = true;
template<class T> inline constexpr bool is_outcome = false;
template<class T, class... E> inline constexpr bool is_outcome<outcome<T, E...>> = true;

template<class... F> struct cases : F... { using F::operator()...; };
template<class... F> cases(F...) -> cases<F...>;

template<class Result, class F>
Result recover_value(F&& handler, const typename Result::error_type& cause) {
    auto call = [&]() -> decltype(auto) {
        if constexpr (std::is_invocable_v<F, const typename Result::error_type&>)
            return std::invoke(std::forward<F>(handler), cause);
        else
            return std::invoke(std::forward<F>(handler));
    };
    if constexpr (std::is_void_v<decltype(call())>) {
        static_assert(std::is_void_v<typename Result::value_type>,
                      "recovery of a value must supply a replacement");
        call();
        return {};
    } else {
        return call();
    }
}
} // namespace fault::detail

template<class T, class... Errors>
class [[nodiscard]] outcome {
    static_assert(std::is_void_v<T> || (std::is_object_v<T> && !std::is_array_v<T>),
                  "store a value or void, use reference_wrapper for borrowed objects");
    static_assert(!fault::detail::is_failure<std::remove_cv_t<T>>, "a failure cannot be the success type");
    using stored = std::conditional_t<std::is_void_v<T>, std::monostate, T>;
public:
    using value_type = T;
    using error_type = fault::failure<Errors...>;

private:
    std::variant<stored, error_type> data_;

    template<std::size_t I, class Self>
    static decltype(auto) checked(Self&& self) noexcept {
        if (self.data_.index() != I) std::abort();
        return std::get<I>(std::forward<Self>(self).data_);
    }

    template<class Self, class F>
    static decltype(auto) apply(Self&& self, F&& f) {
        if constexpr (std::is_void_v<T>) {
            return std::invoke(std::forward<F>(f));
        } else {
            return std::invoke(std::forward<F>(f), std::forward<Self>(self).value());
        }
    }

    template<class Self, class F, class G>
    static decltype(auto) dispatch(Self&& self, F&& ok, G&& fail) {
        static_assert((std::is_invocable_v<G, const Errors&> && ...),
                      "match must handle every error domain");
        if (self) return apply(std::forward<Self>(self), std::forward<F>(ok));
        return self.error().visit(std::forward<G>(fail));
    }

    template<class Self, class F>
    static auto bind(Self&& self, F&& f) {
        using next = std::decay_t<decltype(apply(std::forward<Self>(self), std::forward<F>(f)))>;
        static_assert(fault::detail::is_outcome<next> && std::is_convertible_v<error_type, next>,
                      "and_then must propagate all incoming error domains");
        if (!self) return next(std::forward<Self>(self).error());
        return apply(std::forward<Self>(self), std::forward<F>(f));
    }

public:
    // Never switch alternatives in place: throwing assignment of T must not
    // leave a third, valueless state in a result.
    outcome(const outcome&) = default;
    outcome(outcome&&) = default;
    outcome& operator=(const outcome&) = delete;
    outcome& operator=(outcome&&) = delete;

    template<class U = T, std::enable_if_t<std::is_void_v<U>, int> = 0>
    outcome() noexcept : data_(std::in_place_index<0>) {}

    template<class U, std::enable_if_t<!fault::detail::is_failure<std::decay_t<U>> &&
                                       std::is_convertible_v<U&&, T>, int> = 0>
    outcome(U&& value) noexcept(std::is_nothrow_constructible_v<T, U&&>)
        : data_(std::in_place_index<0>, std::forward<U>(value)) {}

    template<class... Args, std::enable_if_t<std::is_constructible_v<T, Args...>, int> = 0>
    explicit outcome(std::in_place_t, Args&&... args)
        noexcept(std::is_nothrow_constructible_v<T, Args...>)
        : data_(std::in_place_index<0>, std::forward<Args>(args)...) {}

    template<class... From, std::enable_if_t<
        (fault::detail::contains<From, Errors...> && ...), int> = 0>
    outcome(fault::failure<From...> error) noexcept
        : data_(std::in_place_index<1>, std::move(error)) {}

    bool has_value() const noexcept { return data_.index() == 0; }
    explicit operator bool() const noexcept { return has_value(); }
    T* value_if() noexcept { return std::get_if<0>(&data_); }
    const T* value_if() const noexcept { return std::get_if<0>(&data_); }
    error_type* error_if() noexcept { return std::get_if<1>(&data_); }
    const error_type* error_if() const noexcept { return std::get_if<1>(&data_); }
    error_type& error() & noexcept { return checked<1>(*this); }
    const error_type& error() const & noexcept { return checked<1>(*this); }
    error_type&& error() && noexcept { return checked<1>(std::move(*this)); }

    decltype(auto) value() & noexcept {
        if constexpr (std::is_void_v<T>) (void)checked<0>(*this);
        else return checked<0>(*this);
    }
    decltype(auto) value() const & noexcept {
        if constexpr (std::is_void_v<T>) (void)checked<0>(*this);
        else return checked<0>(*this);
    }
    decltype(auto) value() && noexcept {
        if constexpr (std::is_void_v<T>) (void)checked<0>(*this);
        else return checked<0>(std::move(*this));
    }
    decltype(auto) operator*() & noexcept { return value(); }
    decltype(auto) operator*() const & noexcept { return value(); }
    decltype(auto) operator*() && noexcept { return std::move(*this).value(); }
    T* operator->() noexcept { return std::addressof(value()); }
    const T* operator->() const noexcept { return std::addressof(value()); }

    template<class F, class G>
    decltype(auto) match(F&& ok, G&& fail) const & {
        return dispatch(*this, std::forward<F>(ok), std::forward<G>(fail));
    }
    template<class F, class G>
    decltype(auto) match(F&& ok, G&& fail) && {
        return dispatch(std::move(*this), std::forward<F>(ok), std::forward<G>(fail));
    }

    template<auto Code, class F>
    outcome recover(F&& handler) const & {
        if (!*this && error().template is<Code>())
            return fault::detail::recover_value<outcome>(std::forward<F>(handler), error());
        return *this;
    }
    template<auto Code, class F>
    outcome recover(F&& handler) && {
        if (!*this && error().template is<Code>())
            return fault::detail::recover_value<outcome>(std::forward<F>(handler), error());
        return std::move(*this);
    }

    template<class F>
    auto and_then(F&& f) const & { return bind(*this, std::forward<F>(f)); }
    template<class F>
    auto and_then(F&& f) && { return bind(std::move(*this), std::forward<F>(f)); }
};

namespace fault {

template<class... F>
auto handlers(F... f) { return detail::cases{std::move(f)...}; }

enum class status_errc { invalid = 1 };
template<> struct domain<status_errc> {
    static constexpr std::uint32_t id = 0x43505801;
    static constexpr std::string_view name = "cpx.status";
};

namespace detail {
template<class Result, class E, class... Rest>
Result decode_status(cpx_fault_status s) noexcept {
    if (s.domain != domain<E>::id) {
        if constexpr (sizeof...(Rest)) return decode_status<Result, Rest...>(s);
        else return cpx::fail(status_errc::invalid);
    }
    using limits = std::numeric_limits<std::underlying_type_t<E>>;
    if (s.code < static_cast<std::int64_t>((limits::min)()) ||
        s.code > static_cast<std::int64_t>((limits::max)()))
        return cpx::fail(status_errc::invalid);
    return cpx::fail(static_cast<E>(s.code), s.native);
}
} // namespace detail

// The C side can supply unknown IDs and values. Validate the domain and
// representable range before converting the integer to a scoped enum.
template<class E, class... Rest>
outcome<void, E, Rest..., status_errc> from_status(cpx_fault_status s) noexcept {
    static_assert(detail::unique_ids<E, Rest...>(true),
                  "register distinct nonzero domain IDs for the C ABI");
    if (cpx_fault_is_ok(s)) return {};
    using result = outcome<void, E, Rest..., status_errc>;
    return detail::decode_status<result, E, Rest...>(s);
}
} // namespace fault
} // namespace cpx

// A declaration followed by a guard and a second declaration. Like any
// declaration block CPX_TRY must be enclosed in braces in conditional bodies.
#define CPX_TRY(name, ...) \
    auto cpx_fault_result_##name = (__VA_ARGS__); \
    if (!cpx_fault_result_##name) \
        return std::move(cpx_fault_result_##name).error().at(CPX_HERE); \
    auto name = std::move(cpx_fault_result_##name).value()

#define CPX_TRYV(...) \
    do { \
        auto cpx_fault_void_result = (__VA_ARGS__); \
        static_assert(std::is_void_v<typename decltype(cpx_fault_void_result)::value_type>, \
                      "use CPX_TRY to bind a non-void value"); \
        if (!cpx_fault_void_result) \
            return std::move(cpx_fault_void_result).error().at(CPX_HERE); \
    } while (false)
