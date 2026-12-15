#pragma once

#include <cpx/number.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <numeric>
#include <vector>

namespace cpx::combinatorics {

using indices = std::vector<std::size_t>;

namespace detail {

inline bool valid(std::size_t n, const indices& values) {
    for (std::size_t i = 0; i < values.size(); ++i)
        if (values[i] >= n || (i && values[i - 1] >= values[i])) return false;
    return true;
}

inline bool advance(std::size_t n, indices& values) {
    for (auto k = values.size(); k; --k) {
        const auto i = k - 1;
        if (values[i] == n - (values.size() - i)) continue;
        ++values[i];
        for (auto j = k; j < values.size(); ++j) values[j] = values[j - 1] + 1;
        return true;
    }
    return false;
}

// The count of the complete domain must fit in uint64_t for random access.
inline result<std::uint64_t> factorial(std::size_t n) {
    std::uint64_t value = 1;
    for (std::size_t i = 2; i <= n; ++i) {
        if (value > (std::numeric_limits<std::uint64_t>::max)() / i) return errc::too_large;
        value *= i;
    }
    return value;
}

} // namespace detail

// Leave the final combination unchanged and report a successful false.
inline result<bool> next_combination(std::size_t n, indices& values) {
    if (!detail::valid(n, values)) return errc::invalid_argument;
    return detail::advance(n, values);
}

// No cardinality calculation is needed. A visitor returning false stops early.
// The reference is borrowed until the visitor returns.
template<class Visitor>
result<bool> for_each_combination(std::size_t n, std::size_t k, Visitor visit) {
    if (k > n) return errc::invalid_argument;
    if (k > indices{}.max_size()) return errc::too_large;
    indices values(k);
    std::iota(values.begin(), values.end(), std::size_t{0});
    do {
        if (!visit(static_cast<const indices&>(values))) return false;
    } while (detail::advance(n, values));
    return true;
}

// Count the lexicographically earlier blocks using the difference between
// two binomial coefficients, without iterating across missing indices.
inline result<std::uint64_t> combination_rank(std::size_t n, const indices& values) {
    if (!detail::valid(n, values)) return errc::invalid_argument;
    auto total = number::binomial(n, values.size());
    if (!total) return total.error();
    std::uint64_t rank = 0;
    std::size_t first = 0, remaining = values.size();
    for (auto value : values) {
        const auto all = number::binomial(n - first, remaining);
        const auto rest = number::binomial(n - value, remaining);
        // Both count subsets of the already validated domain.
        rank += *all - *rest;
        first = value + 1;
        --remaining;
    }
    return rank;
}

inline result<indices> combination_at(std::size_t n, std::size_t k, std::uint64_t rank) {
    auto total = number::binomial(n, k);
    if (!total) return total.error();
    if (rank >= *total) return errc::invalid_argument;
    indices values;
    if (k > values.max_size()) return errc::too_large;
    values.reserve(k);
    std::size_t first = 0;
    for (auto remaining = k; remaining; --remaining) {
        const auto block = *number::binomial(n - first, remaining);
        auto lo = first, hi = n - remaining;
        while (lo < hi) {
            const auto mid = lo + (hi - lo + 1) / 2;
            const auto skip = block - *number::binomial(n - mid, remaining);
            if (skip <= rank) lo = mid;
            else hi = mid - 1;
        }
        rank -= block - *number::binomial(n - lo, remaining);
        values.push_back(lo);
        first = lo + 1;
    }
    return values;
}

// Lehmer code. The uint64_t domain permits at most 20 elements.
inline result<std::uint64_t> permutation_rank(const indices& values) {
    const auto n = values.size();
    auto count = detail::factorial(n);
    if (!count) return count.error();
    indices pool(n);
    std::iota(pool.begin(), pool.end(), std::size_t{0});
    std::uint64_t rank = 0;
    for (auto value : values) {
        auto it = std::find(pool.begin(), pool.end(), value);
        if (it == pool.end()) return errc::invalid_argument;
        *count /= pool.size();
        rank += static_cast<std::uint64_t>(it - pool.begin()) * *count;
        pool.erase(it);
    }
    return rank;
}

inline result<indices> permutation_at(std::size_t n, std::uint64_t rank) {
    auto count = detail::factorial(n);
    if (!count) return count.error();
    if (rank >= *count) return errc::invalid_argument;
    indices pool(n), out;
    std::iota(pool.begin(), pool.end(), std::size_t{0});
    while (!pool.empty()) {
        *count /= pool.size();
        const auto index = static_cast<std::size_t>(rank / *count);
        rank %= *count;
        out.push_back(pool[index]);
        pool.erase(pool.begin() + index);
    }
    return out;
}

// Adjacent ranks differ by exactly one bit in binary reflected Gray code.
inline constexpr std::uint64_t gray_code(std::uint64_t rank) noexcept {
    return rank ^ (rank >> 1);
}

inline constexpr std::uint64_t gray_rank(std::uint64_t code) noexcept {
    for (unsigned shift = 1; shift < 64; shift *= 2) code ^= code >> shift;
    return code;
}

} // namespace cpx::combinatorics
