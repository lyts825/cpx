#pragma once

#include <cpx/fault.h>
#include <array>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <memory>
#include <new>
#include <string_view>
#include <type_traits>
#include <utility>
#include <variant>

namespace cpx::fault {

// Specialize before first use. An unregistered enum still has a distinct
// C++ type, but cannot be exported as a stable C status.
template<class E>
struct domain {
    static constexpr std::uint32_t id = 0;
    static constexpr std::string_view name = "unregistered";
};

enum class mode : std::uint8_t { minimal, standard, diagnostic };
enum class kind : std::uint8_t { context, field, location, cause };
struct location {
    std::string_view file;
    std::string_view function;
    std::uint32_t line;
};

// Views are valid while the owning failure is alive and unchanged.
struct entry {
    kind type;
    unsigned depth;
    std::string_view key, text;
    std::int64_t code;
    std::int32_t native;
    std::uint32_t number; // source line or cause domain ID
};

inline constexpr std::size_t max_entries = 16;
inline constexpr std::size_t max_text_bytes = 768;

namespace detail {
template<class E, class... Set>
inline constexpr bool contains = (std::is_same_v<E, Set> || ...);

template<class...> inline constexpr bool unique_types = true;
template<class E, class... Rest>
inline constexpr bool unique_types<E, Rest...> = !contains<E, Rest...> && unique_types<Rest...>;

template<class E>
inline constexpr bool valid_domain =
    std::is_enum_v<E> && std::is_same_v<E, std::remove_cv_t<E>> &&
    !std::is_convertible_v<E, std::underlying_type_t<E>> &&
    std::numeric_limits<std::underlying_type_t<E>>::digits <= 63;

template<class... Set>
constexpr bool unique_ids(bool require_registered) {
    constexpr std::array<std::uint32_t, sizeof...(Set)> ids{domain<Set>::id...};
    for (std::size_t i = 0; i < ids.size(); ++i) {
        if (!ids[i]) {
            if (require_registered) return false;
            continue;
        }
        for (std::size_t j = i + 1; j < ids.size(); ++j)
            if (ids[i] == ids[j]) return false;
    }
    return true;
}

// Store offsets rather than borrowed pointers. Copies can travel to another
// thread and adding a cause takes a bounded snapshot, even for self-reference.
struct record {
    std::int64_t code;
    std::int32_t native;
    std::uint32_t number;
    std::uint16_t begin, middle, end;
    std::uint8_t depth;
    kind type;
};

struct block {
    std::array<record, max_entries> rows;
    std::array<char, max_text_bytes> bytes;
    std::uint16_t used = 0, count = 0;

    // Only the initialized prefixes are visible. A short message need not
    // clear or copy the entire reserve on the failure path.
    block() noexcept = default;
    block(const block& src) noexcept : used(src.used), count(src.count) {
        for (std::size_t i = 0; i < count; ++i) rows[i] = src.rows[i];
        std::char_traits<char>::copy(bytes.data(), src.bytes.data(), used);
    }
};

class payload {
    std::int32_t native_;
    mode mode_;
    bool truncated_ = false;
    std::unique_ptr<block> data_;

    void append(std::string_view s) noexcept {
        auto& b = *data_;
        const std::size_t room = b.bytes.size() - b.used;
        if (s.size() > room) {
            std::size_t n = room;
            while (n && (static_cast<unsigned char>(s[n]) & 0xc0) == 0x80) --n;
            s = s.substr(0, n);
            truncated_ = true;
        }
        if (!s.empty()) {
            std::char_traits<char>::copy(b.bytes.data() + b.used, s.data(), s.size());
            b.used += static_cast<std::uint16_t>(s.size());
        }
    }

public:
    payload(std::int32_t native, mode m) noexcept : native_(native), mode_(m) {}
    payload(payload&&) noexcept = default;
    payload& operator=(payload&&) noexcept = default;
    payload(const payload& src) noexcept
        : native_(src.native_), mode_(src.mode_), truncated_(src.truncated_),
          data_(src.data_ ? new (std::nothrow) block(*src.data_) : nullptr) {
        if (src.data_ && !data_) truncated_ = true;
    }
    payload& operator=(const payload& src) noexcept {
        if (this != &src) *this = payload(src);
        return *this;
    }

    std::int32_t native() const noexcept { return native_; }
    mode policy() const noexcept { return mode_; }
    std::size_t size() const noexcept { return data_ ? data_->count : 0; }
    bool truncated() const noexcept { return truncated_; }
    void truncate() noexcept { truncated_ = true; }

    bool push(entry e) noexcept {
        if (!data_ && !truncated_) data_.reset(new (std::nothrow) block);
        if (!data_ || data_->count == max_entries) {
            truncated_ = true;
            return false;
        }
        auto& b = *data_;
        const auto begin = b.used;
        append(e.key);
        const auto middle = b.used;
        append(e.text);
        b.rows[b.count++] = {e.code, e.native, e.number, begin, middle, b.used,
                             static_cast<std::uint8_t>(e.depth), e.type};
        return true;
    }

    entry get(std::size_t i) const noexcept {
        const auto& r = data_->rows[i];
        const std::string_view bytes(data_->bytes.data(), data_->used);
        return {r.type, r.depth, bytes.substr(r.begin, r.middle - r.begin),
                bytes.substr(r.middle, r.end - r.middle), r.code, r.native, r.number};
    }
};
} // namespace detail

template<class... Errors>
class [[nodiscard]] failure {
    static_assert(sizeof...(Errors) > 0, "declare at least one error domain");
    static_assert((detail::valid_domain<Errors> && ...),
                  "error domains must be scoped enums representable as int64_t");
    static_assert(detail::unique_types<Errors...>, "duplicate fault domain type");
    static_assert(detail::unique_ids<Errors...>(false), "duplicate fault domain ID");
    template<class...> friend class failure;
    using codes = std::variant<Errors...>;
    codes code_;
    detail::payload info_;

    void add(entry item) noexcept {
        if (policy() != mode::minimal) info_.push(item);
    }

public:
    template<class E, std::enable_if_t<detail::contains<E, Errors...>, int> = 0>
    explicit failure(E code, std::int32_t native = 0, mode m = mode::standard) noexcept
        : code_(code), info_(native, m) {}

    // A callee's complete error set must be covered by the caller.
    template<class... From, std::enable_if_t<(detail::contains<From, Errors...> && ...), int> = 0>
    failure(failure<From...>&& src) noexcept
        : code_(src.visit([](auto e) -> codes { return e; })),
          info_(std::move(src.info_)) {}

    template<class F>
    decltype(auto) visit(F&& f) const {
        return std::visit(std::forward<F>(f), code_);
    }

    template<class E>
    const E* get_if() const noexcept {
        static_assert(detail::contains<E, Errors...>, "undeclared fault domain");
        return std::get_if<E>(&code_);
    }

    template<auto Code>
    bool is() const noexcept {
        const auto* p = get_if<decltype(Code)>();
        return p && *p == Code;
    }

    std::string_view domain_name() const noexcept {
        return visit([](auto e) -> std::string_view { return domain<decltype(e)>::name; });
    }
    std::uint32_t domain_id() const noexcept {
        return visit([](auto e) -> std::uint32_t { return domain<decltype(e)>::id; });
    }
    std::int64_t code() const noexcept {
        return visit([](auto e) { return static_cast<std::int64_t>(e); });
    }
    std::int32_t native() const noexcept { return info_.native(); }
    mode policy() const noexcept { return info_.policy(); }
    bool truncated() const noexcept { return info_.truncated(); }
    std::size_t size() const noexcept { return info_.size(); }

    template<class F>
    void for_each(F&& f) const {
        const auto count = size();
        for (std::size_t i = 0; i < count; ++i) f(info_.get(i));
    }

    failure& context(std::string_view text) & noexcept {
        add({kind::context, 0, {}, text, 0, 0, 0});
        return *this;
    }
    failure&& context(std::string_view text) && noexcept {
        return std::move(context(text));
    }
    failure& field(std::string_view key, std::string_view value) & noexcept {
        add({kind::field, 0, key, value, 0, 0, 0});
        return *this;
    }
    failure&& field(std::string_view key, std::string_view value) && noexcept {
        return std::move(field(key, value));
    }
    failure& at(location site) & noexcept {
        if (policy() != mode::minimal) {
            const auto pos = site.file.find_last_of("/\\");
            if (pos != site.file.npos) site.file.remove_prefix(pos + 1);
            add({kind::location, 0, site.file, policy() == mode::diagnostic ? site.function :
                 std::string_view{}, 0, 0, site.line});
        }
        return *this;
    }
    failure&& at(location site) && noexcept { return std::move(at(site)); }

    template<class... Other>
    failure& cause(const failure<Other...>& src) & noexcept {
        if (policy() == mode::minimal) return *this;
        const auto count = src.size();
        if (!info_.push({kind::cause, 1, src.domain_name(), {}, src.code(),
                         src.native(), src.domain_id()})) return *this;
        for (std::size_t i = 0; i < count; ++i) {
            auto item = src.info_.get(i);
            ++item.depth;
            if (!info_.push(item)) break;
        }
        if (src.truncated()) info_.truncate();
        return *this;
    }
    template<class... Other>
    failure&& cause(const failure<Other...>& src) && noexcept {
        return std::move(cause(src));
    }

    cpx_fault_status status() const noexcept {
        static_assert(detail::unique_ids<Errors...>(true),
                      "register a nonzero domain ID for every C ABI error");
        return {code(), domain_id(), native()};
    }
};

} // namespace cpx::fault

namespace cpx {
template<class E>
[[nodiscard]] fault::failure<E> fail(E e, fault::mode m = fault::mode::standard) noexcept {
    return fault::failure<E>(e, 0, m);
}
template<class E>
[[nodiscard]] fault::failure<E> fail(E e, std::int32_t native, fault::mode m = fault::mode::standard) noexcept {
    return fault::failure<E>(e, native, m);
}
} // namespace cpx

#define CPX_HERE ::cpx::fault::location{__FILE__, __func__, __LINE__}
#define CPX_FAIL(...) ::cpx::fail(__VA_ARGS__).at(CPX_HERE)
