#pragma once

#include <cpx/result.hpp>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <vector>

namespace cpx::totals {

// Two unsigned limbs encode a signed 128-bit running total. Check sign
// changes before committing either limb, including self-add and self-subtract.
class accumulator {
    using word = std::uint64_t;
    static constexpr word sign = word{1} << 63;
    word high_ = 0, low_ = 0;

public:
    constexpr accumulator() noexcept = default;
    explicit constexpr accumulator(std::int64_t value) noexcept
        : high_(value < 0 ? ~word{0} : 0), low_(static_cast<word>(value)) {}

    result<void> add(accumulator x) {
        const word low = low_ + x.low_;
        const word high = high_ + x.high_ + (low < low_);
        if ((~(high_ ^ x.high_) & (high_ ^ high) & sign) != 0) return errc::too_large;
        low_ = low;
        high_ = high;
        return {};
    }
    result<void> subtract(accumulator x) {
        const word low = low_ - x.low_;
        const word high = high_ - x.high_ - (low_ < x.low_);
        if (((high_ ^ x.high_) & (high_ ^ high) & sign) != 0) return errc::too_large;
        low_ = low;
        high_ = high;
        return {};
    }
    result<void> add(std::int64_t value) { return add(accumulator(value)); }
    result<void> subtract(std::int64_t value) { return subtract(accumulator(value)); }

    result<std::int64_t> value() const {
        if (high_ == 0 && low_ < sign) return static_cast<std::int64_t>(low_);
        if (high_ == ~word{0} && low_ >= sign) return -1 - static_cast<std::int64_t>(~low_);
        return errc::too_large;
    }
    friend bool operator==(accumulator a, accumulator b) {
        return a.high_ == b.high_ && a.low_ == b.low_;
    }
    friend bool operator<(accumulator a, accumulator b) {
        if (a.high_ != b.high_) return (a.high_ ^ sign) < (b.high_ ^ sign);
        return a.low_ < b.low_;
    }
};

// An addressable vector of signed 64-bit values cannot exceed the wide range.
inline result<std::int64_t> sum(const std::vector<std::int64_t>& values) {
    accumulator total;
    for (auto value : values) (void)total.add(value);
    return total.value();
}

class prefix_table {
    std::vector<accumulator> prefix_;
public:
    explicit prefix_table(const std::vector<std::int64_t>& values) {
        prefix_.reserve(values.size() + 1);
        prefix_.emplace_back();
        for (auto x : values) {
            auto next = prefix_.back();
            (void)next.add(x);
            prefix_.push_back(next);
        }
    }
    std::size_t size() const noexcept { return prefix_.empty() ? 0 : prefix_.size() - 1; }
    result<std::int64_t> sum(std::size_t first, std::size_t last) const {
        if (first > last || last > size()) return errc::invalid_argument;
        if (first == last) return std::int64_t{0};
        auto total = prefix_[last];
        (void)total.subtract(prefix_[first]);
        return total.value();
    }
};

} // namespace cpx::totals
