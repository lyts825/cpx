#pragma once

#include <cpx/result.hpp>
#include <cstdint>
#include <limits>
#include <string>
#include <string_view>

namespace cpx::decimal {

enum class rounding { exact, toward_zero, half_away, half_even };

template<unsigned Scale>
class fixed {
    static_assert(Scale <= 18, "a decimal scale must be between 0 and 18");
    using integer = std::int64_t;
    using magnitude = std::uint64_t;
    static constexpr integer lo = (std::numeric_limits<integer>::min)();
    static constexpr integer hi = (std::numeric_limits<integer>::max)();
    integer units_ = 0;

    explicit constexpr fixed(integer units) noexcept : units_(units) {}

    // The magnitude of INT64_MIN fits in an unsigned, but not a signed, integer.
    static constexpr magnitude abs_units(integer n) noexcept {
        return n < 0 ? magnitude(0) - static_cast<magnitude>(n) : static_cast<magnitude>(n);
    }
    static constexpr magnitude limit(bool negative) noexcept {
        return negative ? abs_units(lo) : static_cast<magnitude>(hi);
    }
    static result<fixed> restore(magnitude n, bool negative) {
        if (n > limit(negative)) return errc::too_large;
        if (n == abs_units(lo)) return fixed(lo);
        return fixed(negative ? -static_cast<integer>(n) : static_cast<integer>(n));
    }
    // half is -1, 0, or +1 for a remainder below, at, or above a tie.
    static result<fixed> rounded(magnitude n, bool negative, bool remainder, int half, rounding mode) {
        if (remainder) {
            switch (mode) {
            case rounding::exact: return errc::invalid_data;
            case rounding::toward_zero: break;
            case rounding::half_away: n += half >= 0; break;
            case rounding::half_even: n += half > 0 || (half == 0 && n % 2); break;
            default: return errc::invalid_argument;
            }
        }
        return restore(n, negative);
    }

public:
    constexpr fixed() noexcept = default;
    static constexpr fixed from_units(integer units) noexcept { return fixed(units); }
    constexpr integer units() const noexcept { return units_; }
    static constexpr unsigned scale = Scale;

    static result<fixed> parse(std::string_view value, rounding mode = rounding::exact) {
        const bool negative = !value.empty() && value.front() == '-';
        if (negative || (!value.empty() && value.front() == '+')) value.remove_prefix(1);
        if (value.empty() || value.front() == '.' || value.back() == '.') return errc::invalid_data;
        magnitude n = 0;
        bool point = false, sticky = false;
        unsigned fraction = 0;
        int guard = -1;
        for (char c : value) {
            if (c == '.' && !point) { point = true; continue; }
            if (c < '0' || c > '9') return errc::invalid_data;
            const int digit = c - '0';
            if (point && fraction == Scale) {
                if (guard < 0) guard = digit;
                else sticky = sticky || digit != 0;
                continue;
            }
            if (n > (limit(negative) - digit) / 10) return errc::too_large;
            n = n * 10 + digit;
            if (point) ++fraction;
        }
        for (; fraction < Scale; ++fraction) {
            if (n > limit(negative) / 10) return errc::too_large;
            n *= 10;
        }
        const int half = guard < 5 ? -1 : (guard > 5 || sticky ? 1 : 0);
        return rounded(n, negative, guard > 0 || sticky, half, mode);
    }

    std::string str() const {
        std::string s = std::to_string(abs_units(units_));
        if constexpr (Scale != 0) {
            if (s.size() <= Scale) s.insert(0, Scale + 1 - s.size(), '0');
            s.insert(s.size() - Scale, 1, '.');
        }
        if (units_ < 0) s.insert(0, 1, '-');
        return s;
    }

    result<fixed> add(fixed other) const {
        const integer b = other.units_;
        if ((b > 0 && units_ > hi - b) || (b < 0 && units_ < lo - b)) return errc::too_large;
        return fixed(units_ + b);
    }
    result<fixed> subtract(fixed other) const {
        const integer b = other.units_;
        if ((b > 0 && units_ < lo + b) || (b < 0 && units_ > hi + b)) return errc::too_large;
        return fixed(units_ - b);
    }
    result<fixed> multiply(integer factor) const {
        const bool negative = (units_ < 0) != (factor < 0);
        const auto n = abs_units(units_), f = abs_units(factor);
        if (f && n > limit(negative) / f) return errc::too_large;
        return restore(n * f, negative);
    }
    result<fixed> divide(integer divisor, rounding mode = rounding::exact) const {
        if (!divisor) return errc::invalid_argument;
        const auto n = abs_units(units_), d = abs_units(divisor), r = n % d;
        const int half = r < d - r ? -1 : (r > d - r ? 1 : 0);
        return rounded(n / d, (units_ < 0) != (divisor < 0), r != 0, half, mode);
    }

    friend bool operator==(fixed a, fixed b) noexcept { return a.units_ == b.units_; }
    friend bool operator!=(fixed a, fixed b) noexcept { return !(a == b); }
    friend bool operator<(fixed a, fixed b) noexcept { return a.units_ < b.units_; }
    friend bool operator>(fixed a, fixed b) noexcept { return b < a; }
    friend bool operator<=(fixed a, fixed b) noexcept { return !(b < a); }
    friend bool operator>=(fixed a, fixed b) noexcept { return !(a < b); }
};

} // namespace cpx::decimal
