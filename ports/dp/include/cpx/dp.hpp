#pragma once

#include <cpx/number.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <numeric>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace cpx::dp {

inline constexpr std::size_t default_cell_limit = 16'000'000;

// Return original indices of a strictly increasing subsequence.
template<class T, class Compare = std::less<>>
std::vector<std::size_t> longest_increasing_subsequence(const std::vector<T>& data,
                                                        Compare before = {}) {
    std::vector<std::size_t> tails, previous(data.size());
    for (std::size_t i = 0; i < data.size(); ++i) {
        auto it = std::lower_bound(tails.begin(), tails.end(), i, [&](std::size_t a, std::size_t b) {
            return before(data[a], data[b]);
        });
        if (it != tails.begin()) previous[i] = *(it - 1);
        if (it == tails.end()) tails.push_back(i);
        else if (before(data[i], data[*it])) *it = i;
    }
    for (auto i = tails.size(); i > 1; --i) tails[i - 2] = previous[tails[i - 1]];
    return tails;
}

struct subarray {
    std::size_t start, end;
    std::int64_t sum;
};

inline result<subarray> max_subarray(const std::vector<std::int64_t>& data) {
    if (data.empty()) return errc::invalid_argument;
    subarray best{0, 1, data.front()};
    auto sum = data.front();
    std::size_t start = 0;
    for (std::size_t i = 1; i < data.size(); ++i) {
        if (sum < 0) {
            start = i;
            sum = data[i];
        } else {
            auto next = number::checked_add(sum, data[i]);
            if (!next) return next.error();
            sum = *next;
        }
        if (sum > best.sum) best = {start, i + 1, sum};
    }
    return best;
}

namespace detail {

template<class Char>
result<std::size_t> distance(std::basic_string_view<Char> a, std::basic_string_view<Char> b,
                             std::size_t limit) {
    if (a.size() < b.size()) std::swap(a, b);
    if (b.empty()) return a.size();
    if (a.size() > limit / b.size() || b.size() >= std::vector<std::size_t>().max_size())
        return errc::too_large;
    std::vector<std::size_t> row(b.size() + 1);
    std::iota(row.begin(), row.end(), std::size_t{0});
    for (auto x : a) {
        auto diagonal = row[0]++;
        for (std::size_t j = 0; j < b.size(); ++j) {
            const auto above = row[j + 1];
            row[j + 1] = x == b[j] ? diagonal : 1 + (std::min)({diagonal, above, row[j]});
            diagonal = above;
        }
    }
    return row.back();
}

template<class Char>
result<std::basic_string<Char>> common(std::basic_string_view<Char> a,
                                       std::basic_string_view<Char> b, std::size_t limit) {
    if (a.size() < b.size()) std::swap(a, b);
    if (b.empty()) return std::basic_string<Char>{};
    if (a.size() > (std::min)(limit, std::vector<bool>().max_size()) / b.size() ||
        b.size() >= std::vector<std::size_t>().max_size()) return errc::too_large;

    // One row of lengths and one direction bit per mismatch for recovery.
    std::vector<std::size_t> row(b.size() + 1);
    std::vector<bool> left(a.size() * b.size());
    for (std::size_t i = 0; i < a.size(); ++i) {
        std::size_t diagonal = 0;
        for (std::size_t j = 0; j < b.size(); ++j) {
            const auto above = row[j + 1];
            if (a[i] == b[j]) row[j + 1] = diagonal + 1;
            else if (row[j] > above) {
                row[j + 1] = row[j];
                left[i * b.size() + j] = true;
            }
            diagonal = above;
        }
    }
    std::basic_string<Char> out;
    out.reserve(row.back());
    auto i = a.size(), j = b.size();
    while (i && j) {
        if (a[i - 1] == b[j - 1]) {
            out.push_back(a[i - 1]);
            --i;
            --j;
        } else if (left[(i - 1) * b.size() + j - 1]) --j;
        else --i;
    }
    std::reverse(out.begin(), out.end());
    return out;
}

} // namespace detail

inline result<std::size_t> edit_distance(std::string_view a, std::string_view b,
                                          std::size_t limit = default_cell_limit) {
    return detail::distance(a, b, limit);
}

inline result<std::size_t> edit_distance(std::u32string_view a, std::u32string_view b,
                                          std::size_t limit = default_cell_limit) {
    return detail::distance(a, b, limit);
}

inline result<std::string> lcs(std::string_view a, std::string_view b,
                               std::size_t limit = default_cell_limit) {
    return detail::common(a, b, limit);
}

inline result<std::u32string> lcs(std::u32string_view a, std::u32string_view b,
                                  std::size_t limit = default_cell_limit) {
    return detail::common(a, b, limit);
}

struct selection {
    std::int64_t value = 0;
    std::vector<std::size_t> indices;
};

struct item {
    std::size_t weight;
    std::int64_t value;
};

// 0/1 knapsack. Iterate capacities backwards so even a zero-weight item can
// be selected at most once. On ties retain the earlier solution.
inline result<selection> knapsack(const std::vector<item>& items, std::size_t capacity,
                                   std::size_t limit = default_cell_limit) {
    if (items.empty()) return selection{};
    if (capacity >= std::vector<std::int64_t>().max_size()) return errc::too_large;
    const auto width = capacity + 1;
    if (items.size() > (std::min)(limit, std::vector<bool>().max_size()) / width)
        return errc::too_large;
    std::vector<std::int64_t> best(width);
    std::vector<bool> take(width * items.size());
    for (std::size_t i = 0; i < items.size(); ++i) {
        const auto& current = items[i];
        if (current.value <= 0) continue;
        for (auto end = width; end > current.weight; --end) {
            const auto w = end - 1;
            auto value = number::checked_add(best[w - current.weight], current.value);
            if (!value) return value.error();
            if (*value <= best[w]) continue;
            best[w] = *value;
            take[i * width + w] = true;
        }
    }
    selection out;
    out.value = best.back();
    for (auto i = items.size(); i > 0; --i) {
        if (!take[(i - 1) * width + capacity]) continue;
        out.indices.push_back(i - 1);
        capacity -= items[i - 1].weight;
    }
    std::reverse(out.indices.begin(), out.indices.end());
    return out;
}

// Reuse denominations freely and return a shortest list of coin values.
inline result<std::vector<std::size_t>> min_coins(const std::vector<std::size_t>& coins,
                                                  std::size_t target,
                                                  std::size_t limit = default_cell_limit) {
    for (auto coin : coins)
        if (!coin) return errc::invalid_argument;
    if (!target) return std::vector<std::size_t>{};
    if (coins.empty()) return errc::not_found;
    if (target > limit / coins.size() || target >= std::vector<std::size_t>().max_size())
        return errc::too_large;
    std::vector<std::size_t> best(target + 1, target + 1);
    best[0] = 0;
    for (std::size_t w = 1; w <= target; ++w) {
        for (auto coin : coins)
            if (coin <= w && best[w - coin] < best[w]) best[w] = best[w - coin] + 1;
    }
    if (best[target] > target) return errc::not_found;
    std::vector<std::size_t> out;
    out.reserve(best[target]);
    while (target) {
        for (auto coin : coins) {
            if (coin <= target && best[target - coin] + 1 == best[target]) {
                out.push_back(coin);
                target -= coin;
                break;
            }
        }
    }
    return out;
}

struct job {
    std::int64_t start, end, value;
};

// Half-open intervals. The selected original indices are in chronological order.
inline result<selection> weighted_schedule(const std::vector<job>& jobs) {
    for (const auto& j : jobs)
        if (j.start >= j.end) return errc::invalid_argument;

    std::vector<std::size_t> order(jobs.size()), previous(jobs.size());
    std::iota(order.begin(), order.end(), std::size_t{0});
    std::sort(order.begin(), order.end(), [&](std::size_t a, std::size_t b) {
        if (jobs[a].end == jobs[b].end) return a < b;
        return jobs[a].end < jobs[b].end;
    });
    std::vector<std::int64_t> best(jobs.size() + 1);
    for (std::size_t i = 0; i < order.size(); ++i) {
        const auto& current = jobs[order[i]];
        auto it = std::upper_bound(order.begin(), order.begin() + i, current.start,
            [&](std::int64_t start, std::size_t id) { return start < jobs[id].end; });
        previous[i] = static_cast<std::size_t>(it - order.begin());
        auto value = number::checked_add(best[previous[i]], current.value);
        if (!value) return value.error();
        best[i + 1] = (std::max)(best[i], *value);
    }
    selection out;
    out.value = best.back();
    for (auto i = jobs.size(); i > 0; ) {
        if (best[i] == best[i - 1]) --i;
        else {
            out.indices.push_back(order[i - 1]);
            i = previous[i - 1];
        }
    }
    std::reverse(out.indices.begin(), out.indices.end());
    return out;
}

} // namespace cpx::dp
