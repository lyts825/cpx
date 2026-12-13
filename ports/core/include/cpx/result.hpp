#pragma once

#include <optional>
#include <utility>

namespace cpx {

enum class errc {
    ok, invalid_argument, not_found, unavailable, permission_denied,
    already_exists, too_large, io_error, invalid_data, no_worker
};

struct error {
    errc code;
    int native = 0;
};

// Check the result before dereferencing it. No throwing accessors are needed.
template<class T>
class [[nodiscard]] result {
    std::optional<T> value_;
    cpx::error error_;
public:
    result(T value) : value_(std::move(value)), error_{errc::ok} {}
    result(errc code, int native = 0) : error_{code, native} {}
    result(cpx::error e) : error_(e) {}
    explicit operator bool() const noexcept { return value_.has_value(); }
    cpx::error error() const noexcept { return error_; }
    const T& operator*() const & noexcept { return *value_; }
    T& operator*() & noexcept { return *value_; }
    T&& operator*() && noexcept { return std::move(*value_); }
    const T* operator->() const noexcept { return &*value_; }
    T* operator->() noexcept { return &*value_; }
};

template<>
class [[nodiscard]] result<void> {
    cpx::error error_;
public:
    result(errc code = errc::ok, int native = 0) : error_{code, native} {}
    result(cpx::error e) : error_(e) {}
    explicit operator bool() const noexcept { return error_.code == errc::ok; }
    cpx::error error() const noexcept { return error_; }
};

} // namespace cpx
