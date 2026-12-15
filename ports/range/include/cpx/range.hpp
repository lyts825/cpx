#pragma once

#include <cpx/number.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <utility>
#include <vector>

namespace cpx::range {

// All ranges are zero-based and half-open.
class prefix_sums {
    std::vector<std::int64_t> sums_;
    prefix_sums() = default;
public:
    static result<prefix_sums> build(const std::vector<std::int64_t>& values) {
        prefix_sums out;
        out.sums_.reserve(values.size());
        std::int64_t total = 0;
        for (auto value : values) {
            auto next = number::checked_add(total, value);
            if (!next) return next.error();
            out.sums_.push_back(total = *next);
        }
        return out;
    }

    std::size_t size() const noexcept { return sums_.size(); }
    result<std::int64_t> sum(std::size_t first, std::size_t last) const {
        if (first > last || last > size()) return errc::invalid_argument;
        if (first == last) return std::int64_t{0};
        return number::checked_sub(sums_[last - 1], first ? sums_[first - 1] : 0);
    }
};

class prefix_grid {
    std::vector<std::vector<std::int64_t>> cells_;
    prefix_grid() = default;

    std::int64_t prefix(std::size_t row, std::size_t col) const {
        return row && col ? cells_[row - 1][col - 1] : 0;
    }

public:
    static result<prefix_grid> build(std::vector<std::vector<std::int64_t>> rows) {
        for (std::size_t r = 0; r < rows.size(); ++r) {
            if (rows[r].size() != rows.front().size()) return errc::invalid_argument;
            std::int64_t horizontal = 0;
            for (std::size_t c = 0; c < rows[r].size(); ++c) {
                auto next = number::checked_add(horizontal, rows[r][c]);
                if (!next) return next.error();
                horizontal = *next;
                auto cell = number::checked_add(horizontal, r ? rows[r - 1][c] : 0);
                if (!cell) return cell.error();
                rows[r][c] = *cell;
            }
        }
        prefix_grid out;
        out.cells_ = std::move(rows);
        return out;
    }

    std::size_t rows() const noexcept { return cells_.size(); }
    std::size_t columns() const noexcept { return cells_.empty() ? 0 : cells_.front().size(); }

    result<std::int64_t> sum(std::size_t top, std::size_t left,
                              std::size_t bottom, std::size_t right) const {
        if (top > bottom || bottom > rows() || left > right || right > columns())
            return errc::invalid_argument;
        if (top == bottom || left == right) return std::int64_t{0};
        auto full = number::checked_sub(prefix(bottom, right), prefix(bottom, left));
        if (!full) return full.error();
        auto above = number::checked_sub(prefix(top, right), prefix(top, left));
        if (!above) return above.error();
        return number::checked_sub(*full, *above);
    }
};

class fenwick {
    std::vector<std::int64_t> blocks_;

    // Recover one element from its block. Every element fits in int64_t by
    // construction, even when the intervening subtractions would overflow.
    std::int64_t point(std::size_t index) const {
        auto bits = static_cast<std::uint64_t>(blocks_[index]);
        const auto start = index & (index + 1);
        for (auto i = index; i > start; i &= i - 1)
            bits -= static_cast<std::uint64_t>(blocks_[i - 1]);
        if (bits <= static_cast<std::uint64_t>((std::numeric_limits<std::int64_t>::max)()))
            return static_cast<std::int64_t>(bits);
        return -1 - static_cast<std::int64_t>(~bits);
    }

    result<std::int64_t> prefix(std::size_t end) const {
        std::int64_t total = 0;
        for (; end; end &= end - 1) {
            auto next = number::checked_add(total, blocks_[end - 1]);
            if (!next) return next.error();
            total = *next;
        }
        return total;
    }

public:
    explicit fenwick(std::size_t size) : blocks_(size, 0) {}

    static result<fenwick> build(std::vector<std::int64_t> values) {
        for (std::size_t i = 0; i < values.size(); ++i) {
            const auto parent = i | (i + 1);
            if (parent >= values.size()) continue;
            auto sum = number::checked_add(values[parent], values[i]);
            if (!sum) return sum.error();
            values[parent] = *sum;
        }
        fenwick out(0);
        out.blocks_ = std::move(values);
        return out;
    }

    std::size_t size() const noexcept { return blocks_.size(); }

    result<void> add(std::size_t index, std::int64_t delta) {
        if (index >= size()) return errc::invalid_argument;
        if (!number::checked_add(point(index), delta)) return errc::too_large;
        // Validate the entire path before changing any block.
        for (auto i = index; i < size(); i |= i + 1)
            if (!number::checked_add(blocks_[i], delta)) return errc::too_large;
        for (auto i = index; i < size(); i |= i + 1) blocks_[i] += delta;
        return {};
    }

    result<std::int64_t> sum(std::size_t first, std::size_t last) const {
        if (first > last || last > size()) return errc::invalid_argument;
        if (first == last) return std::int64_t{0};
        if (last - first == 1) return point(first);
        auto a = prefix(first), b = prefix(last);
        if (!a || !b) return errc::too_large;
        return number::checked_sub(*b, *a);
    }
};

// combine must be associative, with a two-sided identity. It need not commute.
template<class T, class Combine>
class segment_tree {
    std::vector<T> nodes_;
    T identity_;
    Combine combine_;

    void refresh(std::size_t i) {
        nodes_[i] = combine_(nodes_[2 * i], nodes_[2 * i + 1]);
    }

public:
    segment_tree(const std::vector<T>& values, T identity, Combine combine)
        : nodes_(values.size(), identity), identity_(std::move(identity)), combine_(std::move(combine)) {
        nodes_.insert(nodes_.end(), values.begin(), values.end());
        for (auto i = size(); i > 1; --i) refresh(i - 1);
    }
    std::size_t size() const noexcept { return nodes_.size() / 2; }

    result<void> set(std::size_t index, T value) {
        if (index >= size()) return errc::invalid_argument;
        index += size();
        nodes_[index] = std::move(value);
        while (index > 1) refresh(index /= 2);
        return {};
    }

    result<T> fold(std::size_t first, std::size_t last) const {
        if (first > last || last > size()) return errc::invalid_argument;
        auto left = identity_, right = identity_;
        first += size();
        last += size();
        while (first < last) {
            if (first & 1) left = combine_(left, nodes_[first++]);
            if (last & 1) right = combine_(nodes_[--last], right);
            first /= 2;
            last /= 2;
        }
        return combine_(left, right);
    }
};

// Static range minimum (maximum with std::greater<>).
template<class T, class Compare = std::less<>>
class sparse_table {
    std::vector<std::vector<T>> levels_;
    std::vector<unsigned> logs_;
    Compare before_;

    const T& choose(const T& a, const T& b) const { return before_(b, a) ? b : a; }

public:
    explicit sparse_table(std::vector<T> data, Compare before = {})
        : logs_(data.size() + 1), before_(std::move(before)) {
        const std::size_t n = data.size();
        for (std::size_t i = 2; i <= n; ++i) logs_[i] = logs_[i / 2] + 1;
        levels_.push_back(std::move(data));
        for (std::size_t half = 1; half <= n / 2; half *= 2) {
            const auto& prev = levels_.back();
            std::vector<T> row;
            row.reserve(n - 2 * half + 1);
            for (std::size_t i = 0; i <= n - 2 * half; ++i)
                row.push_back(choose(prev[i], prev[i + half]));
            levels_.push_back(std::move(row));
        }
    }
    std::size_t size() const noexcept { return levels_.empty() ? 0 : levels_.front().size(); }
    result<T> query(std::size_t first, std::size_t last) const {
        if (first >= last || last > size()) return errc::invalid_argument;
        const auto k = logs_[last - first];
        const auto& row = levels_[k];
        return choose(row[first], row[last - (std::size_t{1} << k)]);
    }
};

struct interval {
    std::int64_t start;
    std::int64_t end;
};

inline result<std::vector<interval>> merge_intervals(std::vector<interval> values,
                                                       bool merge_touching = true) {
    for (const auto& v : values)
        if (v.start > v.end) return errc::invalid_argument;
    std::sort(values.begin(), values.end(), [](interval a, interval b) { return a.start < b.start; });
    std::size_t n = 0;
    for (auto v : values) {
        if (v.start == v.end) continue;
        if (!n || values[n-1].end < v.start || (!merge_touching && values[n-1].end == v.start))
            values[n++] = v;
        else values[n-1].end = (std::max)(values[n-1].end, v.end);
    }
    values.resize(n);
    return values;
}

} // namespace cpx::range
