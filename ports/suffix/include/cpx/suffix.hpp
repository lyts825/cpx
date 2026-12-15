#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <numeric>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace cpx::suffix {

namespace detail {

struct table {
    std::vector<std::size_t> order, lcp;
};

// Rank zero is the implicit end of the string. Rank one is reserved for
// a separator, so all 256 possible input bytes can occur in either string.
inline void append(std::vector<std::size_t>& symbols, std::string_view text) {
    for (unsigned char c : text) symbols.push_back(std::size_t{c} + 2);
}

inline table build(const std::vector<std::size_t>& symbols) {
    const auto n = symbols.size();
    table out;
    out.order.resize(n);
    std::iota(out.order.begin(), out.order.end(), std::size_t{0});
    out.lcp.resize(n);
    if (n < 2) return out;

    auto rank = symbols;
    std::vector<std::size_t> temp(n), buckets;
    std::size_t classes = 257;
    for (std::size_t width = 1; width < n; width *= 2) {
        auto tail = [&](std::size_t i) { return i < n - width ? rank[i + width] : std::size_t{0}; };
        auto sort_by = [&](const auto& from, auto& to, auto key) {
            buckets.assign(classes + 1, 0);
            for (auto i : from) ++buckets[key(i)];
            std::size_t offset = 0;
            for (auto& count : buckets) {
                const auto length = count;
                count = offset;
                offset += length;
            }
            for (auto i : from) to[buckets[key(i)]++] = i;
        };
        sort_by(out.order, temp, tail);
        sort_by(temp, out.order, [&](std::size_t i) { return rank[i]; });
        classes = 1;
        temp[out.order[0]] = classes;
        for (std::size_t i = 1; i < n; ++i) {
            const auto a = out.order[i - 1], b = out.order[i];
            if (rank[a] != rank[b] || tail(a) != tail(b)) ++classes;
            temp[b] = classes;
        }
        rank.swap(temp);
        if (classes == n || width >= n - width) break;
    }

    // Kasai's algorithm. Final ranks are one-based.
    std::size_t length = 0;
    for (std::size_t i = 0; i < n; ++i) {
        const auto k = rank[i] - 1;
        if (!k) {
            length = 0;
            continue;
        }
        const auto j = out.order[k - 1];
        while (length < n - i && length < n - j &&
               symbols[i + length] == symbols[j + length]) ++length;
        out.lcp[k] = length;
        if (length) --length;
    }
    return out;
}

} // namespace detail

struct span {
    std::size_t start = 0, length = 0;
};

class index {
    std::string text_;
    detail::table table_;

    std::size_t bound(std::string_view pattern, bool upper) const {
        std::size_t l = 0, r = text_.size();
        while (l < r) {
            const auto mid = l + (r - l) / 2;
            const auto start = table_.order[mid];
            const auto cmp = std::string_view(text_).substr(start, pattern.size()).compare(pattern);
            if (cmp < 0 || (upper && cmp == 0)) l = mid + 1;
            else r = mid;
        }
        return l;
    }

public:
    explicit index(std::string_view text) : text_(text) {
        std::vector<std::size_t> symbols;
        symbols.reserve(text.size());
        detail::append(symbols, text);
        table_ = detail::build(symbols);
    }

    std::string_view text() const noexcept { return text_; }
    const std::vector<std::size_t>& suffix_array() const noexcept { return table_.order; }
    const std::vector<std::size_t>& lcp() const noexcept { return table_.lcp; }

    // The returned half-open interval indexes suffix_array(), not the text.
    result<std::pair<std::size_t, std::size_t>> equal_range(std::string_view pattern) const {
        if (pattern.empty()) return errc::invalid_argument;
        return std::make_pair(bound(pattern, false), bound(pattern, true));
    }

    result<std::vector<std::size_t>> occurrences(std::string_view pattern,
                                                  std::size_t limit = 1'000'000) const {
        auto range = equal_range(pattern);
        if (!range) return range.error();
        if (range->second - range->first > limit) return errc::too_large;
        const auto& sa = table_.order;
        std::vector<std::size_t> out(sa.begin() + range->first, sa.begin() + range->second);
        std::sort(out.begin(), out.end());
        return out;
    }

    // Repetitions may overlap. Break ties by the earliest byte offset.
    span longest_repeated() const {
        span best;
        for (std::size_t i = 1; i < table_.order.size(); ++i) {
            const auto length = table_.lcp[i];
            const auto start = (std::min)(table_.order[i - 1], table_.order[i]);
            if (length > best.length || (length == best.length && start < best.start))
                best = {start, length};
        }
        return best;
    }

    result<std::uint64_t> distinct_count() const {
        std::uint64_t count = 0;
        for (std::size_t i = 0; i < table_.order.size(); ++i) {
            const auto add = text_.size() - table_.order[i] - table_.lcp[i];
            if (add > (std::numeric_limits<std::uint64_t>::max)() - count) return errc::too_large;
            count += add;
        }
        return count;
    }
};

struct common_span {
    std::size_t first = 0, second = 0, length = 0;
};

// Prefer the lexicographically smallest longest match, then the earliest
// occurrence in each string. The separator cannot match an input byte.
inline result<common_span> longest_common_substring(std::string_view a, std::string_view b) {
    if (a.empty() || b.empty()) return common_span{};
    std::vector<std::size_t> symbols;
    if (a.size() >= symbols.max_size() || b.size() > symbols.max_size() - a.size() - 1)
        return errc::too_large;
    symbols.reserve(a.size() + b.size() + 1);
    detail::append(symbols, a);
    symbols.push_back(1);
    detail::append(symbols, b);
    auto table = detail::build(symbols);
    common_span best;
    std::size_t anchor = 0;
    for (std::size_t i = 1; i < table.order.size(); ++i) {
        const auto x = table.order[i - 1], y = table.order[i];
        if ((x < a.size()) == (y < a.size()) || table.lcp[i] <= best.length) continue;
        best.length = table.lcp[i];
        anchor = i;
    }
    if (!best.length) return best;
    while (anchor && table.lcp[anchor] >= best.length) --anchor;
    best.first = a.size();
    best.second = b.size();
    for (auto i = anchor; i < table.order.size(); ++i) {
        if (i != anchor && table.lcp[i] < best.length) break;
        const auto offset = table.order[i];
        if (offset < a.size()) best.first = (std::min)(best.first, offset);
        else best.second = (std::min)(best.second, offset - a.size() - 1);
    }
    return best;
}

// First byte of the smallest cyclic rotation. Do not materialize text + text.
inline std::size_t minimal_rotation(std::string_view text) {
    const auto n = text.size();
    if (n < 2) return 0;
    std::size_t a = 0, b = 1, equal = 0;
    while (a < n && b < n && equal < n) {
        const auto x = static_cast<unsigned char>(text[(a + equal) % n]);
        const auto y = static_cast<unsigned char>(text[(b + equal) % n]);
        if (x == y) {
            ++equal;
            continue;
        }
        auto& worse = x > y ? a : b;
        worse += equal + 1;
        if (a == b) ++worse;
        equal = 0;
    }
    return (std::min)(a, b);
}

} // namespace cpx::suffix
