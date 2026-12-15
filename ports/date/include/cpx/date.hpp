#pragma once

#include <cpx/result.hpp>
#include <cstdint>
#include <string>
#include <string_view>

namespace cpx::date {

constexpr bool leap_year(int year) noexcept {
    return year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
}

namespace detail {

constexpr int month_length(int year, int month) noexcept {
    constexpr int lengths[] = {31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31};
    return lengths[month - 1] + (month == 2 && leap_year(year));
}

// Day zero is Monday, 0001-01-01 in the proleptic Gregorian calendar.
constexpr int before_year(int year) noexcept {
    const int n = year - 1;
    return n * 365 + n / 4 - n / 100 + n / 400;
}

} // namespace detail

class day {
    int year_, month_, day_;

    constexpr day(int y, int m, int d) noexcept : year_(y), month_(m), day_(d) {}

    int index() const noexcept {
        constexpr int starts[] = {0, 31, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334};
        return detail::before_year(year_) + starts[month_ - 1] +
               (month_ > 2 && leap_year(year_)) + day_ - 1;
    }

    static day from_index(int n) noexcept {
        int low = 1, high = 10000;
        while (low + 1 < high) {
            int mid = (low + high) / 2;
            if (detail::before_year(mid) <= n) low = mid;
            else high = mid;
        }
        n -= detail::before_year(low);
        int month = 1;
        while (n >= detail::month_length(low, month)) {
            n -= detail::month_length(low, month);
            ++month;
        }
        return {low, month, n + 1};
    }

    friend result<day> make(int, int, int);

public:
    int year() const noexcept { return year_; }
    int month() const noexcept { return month_; }
    int day_of_month() const noexcept { return day_; }
    int weekday() const noexcept { return index() % 7 + 1; } // Monday = 1
    day start_of_week() const noexcept { return from_index(index() / 7 * 7); }
    int days_until(day other) const noexcept { return other.index() - index(); }

    result<day> add_days(std::int64_t offset) const {
        const int n = index();
        if (offset < -n || offset >= detail::before_year(10000) - n) return errc::too_large;
        return from_index(n + static_cast<int>(offset));
    }

    // Clamp dates such as January 31 to the last day of the destination month.
    result<day> add_months(std::int64_t offset) const {
        const int n = (year_ - 1) * 12 + month_ - 1;
        if (offset < -n || offset >= 9999 * 12 - n) return errc::too_large;
        const int shifted = n + static_cast<int>(offset);
        const int y = shifted / 12 + 1, m = shifted % 12 + 1;
        const int last = detail::month_length(y, m);
        return day(y, m, day_ > last ? last : day_);
    }

    std::string str() const {
        std::string out = "0000-00-00";
        auto put = [&](int pos, int n) {
            out[pos] = static_cast<char>('0' + n / 10);
            out[pos + 1] = static_cast<char>('0' + n % 10);
        };
        put(0, year_ / 100);
        put(2, year_ % 100);
        put(5, month_);
        put(8, day_);
        return out;
    }

    friend bool operator==(day a, day b) noexcept { return a.index() == b.index(); }
    friend bool operator!=(day a, day b) noexcept { return !(a == b); }
    friend bool operator<(day a, day b) noexcept { return a.index() < b.index(); }
    friend bool operator>(day a, day b) noexcept { return b < a; }
    friend bool operator<=(day a, day b) noexcept { return !(b < a); }
    friend bool operator>=(day a, day b) noexcept { return !(a < b); }
};

inline result<day> make(int year, int month, int number) {
    if (year < 1 || year > 9999 || month < 1 || month > 12 ||
        number < 1 || number > detail::month_length(year, month))
        return errc::invalid_argument;
    return day(year, month, number);
}

inline result<day> parse(std::string_view s) {
    if (s.size() != 10 || s[4] != '-' || s[7] != '-') return errc::invalid_data;
    int y = 0, m = 0, d = 0;
    for (int i = 0; i < 10; ++i) {
        if (i == 4 || i == 7) continue;
        if (s[i] < '0' || s[i] > '9') return errc::invalid_data;
        int& part = i < 4 ? y : i < 7 ? m : d;
        part = part * 10 + s[i] - '0';
    }
    auto value = make(y, m, d);
    if (!value) return errc::invalid_data;
    return value;
}

} // namespace cpx::date
