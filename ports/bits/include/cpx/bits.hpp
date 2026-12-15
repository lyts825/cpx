#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <array>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <vector>

namespace cpx::bits {

class dynamic_bitset {
    using word = std::uint64_t;
    static constexpr unsigned width = 64;
    std::size_t length_;
    std::vector<word> words_;

    static word mask(std::size_t bit) { return word{1} << (bit % width); }

    void trim() {
        if (size() % width) words_.back() &= mask(size()) - 1;
    }

    static unsigned population(word x) {
        unsigned n = 0;
        for (; x; x &= x - 1) ++n;
        return n;
    }

    // Reading lower words before overwriting them allows both << and |= <<.
    void left(std::size_t amount, bool keep) {
        if (amount >= size()) {
            if (!keep) reset();
            return;
        }
        const auto whole = amount / width;
        const auto part = amount % width;
        for (auto end = words_.size(); end > whole; --end) {
            const auto src = end - 1 - whole;
            word shifted = words_[src] << part;
            if (part && src) shifted |= words_[src - 1] >> (width - part);
            if (keep) words_[end - 1] |= shifted;
            else words_[end - 1] = shifted;
        }
        if (!keep) std::fill_n(words_.begin(), whole, word{0});
        trim();
    }

public:
    explicit dynamic_bitset(std::size_t bits, bool fill = false)
        : length_(bits), words_(bits / width + (bits % width != 0), fill ? ~word{0} : 0) {
        trim();
    }

    std::size_t size() const noexcept { return words_.empty() ? 0 : length_; }
    bool any() const {
        return std::any_of(words_.begin(), words_.end(), [](word x) { return x != 0; });
    }
    void reset() { std::fill(words_.begin(), words_.end(), word{0}); }
    void flip_all() {
        for (auto& x : words_) x = ~x;
        trim();
    }

    result<bool> test(std::size_t bit) const {
        if (bit >= size()) return errc::invalid_argument;
        return (words_[bit / width] & mask(bit)) != 0;
    }
    result<void> set(std::size_t bit, bool value = true) {
        if (bit >= size()) return errc::invalid_argument;
        auto& dst = words_[bit / width];
        if (value) dst |= mask(bit);
        else dst &= ~mask(bit);
        return {};
    }
    result<void> flip(std::size_t bit) {
        if (bit >= size()) return errc::invalid_argument;
        words_[bit / width] ^= mask(bit);
        return {};
    }

    result<void> and_with(const dynamic_bitset& other) {
        if (size() != other.size()) return errc::invalid_argument;
        for (std::size_t i = 0; i < words_.size(); ++i) words_[i] &= other.words_[i];
        return {};
    }
    result<void> or_with(const dynamic_bitset& other) {
        if (size() != other.size()) return errc::invalid_argument;
        for (std::size_t i = 0; i < words_.size(); ++i) words_[i] |= other.words_[i];
        return {};
    }
    result<void> xor_with(const dynamic_bitset& other) {
        if (size() != other.size()) return errc::invalid_argument;
        for (std::size_t i = 0; i < words_.size(); ++i) words_[i] ^= other.words_[i];
        return {};
    }

    void shift_left(std::size_t amount) { left(amount, false); }
    void or_shifted(std::size_t amount) { left(amount, true); }
    void shift_right(std::size_t amount) {
        if (amount >= size()) return reset();
        const auto whole = amount / width;
        const auto part = amount % width;
        for (std::size_t src = whole; src < words_.size(); ++src) {
            word shifted = words_[src] >> part;
            if (part && src + 1 < words_.size()) shifted |= words_[src + 1] << (width - part);
            words_[src - whole] = shifted;
        }
        std::fill_n(words_.rbegin(), whole, word{0});
    }

    result<std::size_t> rank(std::size_t end) const {
        if (end > size()) return errc::invalid_argument;
        std::size_t n = 0;
        for (std::size_t i = 0; i < end / width; ++i) n += population(words_[i]);
        if (end % width) n += population(words_[end / width] & (mask(end) - 1));
        return n;
    }
    std::size_t count() const { return *rank(size()); }

    // Zero-based selection among the set bits, lowest index first.
    result<std::size_t> select(std::size_t k) const {
        for (std::size_t i = 0; i < words_.size(); ++i) {
            auto x = words_[i];
            const auto n = population(x);
            if (k >= n) {
                k -= n;
                continue;
            }
            while (k) {
                x &= x - 1;
                --k;
            }
            return i * width + population((x & (word{0} - x)) - 1);
        }
        return errc::not_found;
    }
};

// One pivot per bit. Each combination corresponds to the XOR of a subset.
class xor_basis {
    using word = std::uint64_t;
    std::array<word, 64> rows_{};
    unsigned rank_ = 0;

    word reduce(word x) const {
        for (unsigned i = 64; i; --i) x = (std::min)(x, x ^ rows_[i - 1]);
        return x;
    }

public:
    unsigned rank() const noexcept { return rank_; }
    bool contains(word value) const { return reduce(value) == 0; }

    bool insert(word value) {
        value = reduce(value);
        if (!value) return false;
        unsigned bit = 0;
        for (auto x = value; x > 1; x >>= 1) ++bit;
        rows_[bit] = value;
        ++rank_;
        return true;
    }

    void merge(const xor_basis& other) {
        for (auto x : other.rows_)
            if (x) insert(x);
    }

    word maximum(word seed = 0) const {
        for (unsigned i = 64; i; --i) seed = (std::max)(seed, seed ^ rows_[i - 1]);
        return seed;
    }
};

inline result<bool> subset_sum(const std::vector<std::size_t>& values, std::size_t target,
                               std::size_t max_target = 10'000'000) {
    if (target > max_target || target == (std::numeric_limits<std::size_t>::max)())
        return errc::too_large;
    if (!target) return true;
    dynamic_bitset possible(target + 1);
    (void)possible.set(0);
    for (auto value : values) {
        if (!value || value > target) continue;
        possible.or_shifted(value);
        if (*possible.test(target)) return true;
    }
    return false;
}

} // namespace cpx::bits
