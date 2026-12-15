#pragma once

#include <cpx/geometry.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <queue>
#include <set>
#include <utility>
#include <vector>

namespace cpx::spatial {

using geometry::point;

namespace detail {

// Two full-range int32 differences can require 65 bits after squaring.
// Lexicographic comparison of (carry, low word) is exact.
using squared = std::pair<bool, std::uint64_t>;

inline squared axis_distance(std::int32_t a, std::int32_t b) {
    const auto d = std::int64_t{a} - b;
    const auto magnitude = static_cast<std::uint64_t>(d < 0 ? -d : d);
    return {false, magnitude * magnitude};
}

inline squared distance_key(point a, point b) {
    const auto dx = axis_distance(a.x, b.x).second;
    const auto dy = axis_distance(a.y, b.y).second;
    return {dx + dy < dx, dx + dy};
}

struct entry { point p; std::size_t id; };

inline std::vector<entry> indexed(const std::vector<point>& points) {
    std::vector<entry> out;
    out.reserve(points.size());
    for (std::size_t i = 0; i < points.size(); ++i) out.push_back({points[i], i});
    return out;
}

} // namespace detail

class kd_tree {
    using candidate = std::pair<detail::squared, std::size_t>;
    using heap = std::priority_queue<candidate>;
    std::vector<detail::entry> data_;

    static std::int32_t axis(point p, bool y) { return y ? p.y : p.x; }

    void partition(std::size_t l, std::size_t r, bool y) {
        if (r - l < 2) return;
        const auto mid = l + (r - l) / 2;
        std::nth_element(data_.begin() + l, data_.begin() + mid, data_.begin() + r,
            [y](const auto& a, const auto& b) {
                const auto x1 = axis(a.p, y), x2 = axis(b.p, y);
                return x1 != x2 ? x1 < x2 : a.id < b.id;
            });
        partition(l, mid, !y);
        partition(mid + 1, r, !y);
    }

    void search(std::size_t l, std::size_t r, bool y, point q, std::size_t k, heap& best) const {
        if (l == r) return;
        const auto mid = l + (r - l) / 2;
        const auto& item = data_[mid];
        const candidate current{detail::distance_key(item.p, q), item.id};
        if (best.size() < k) best.push(current);
        else if (current < best.top()) {
            best.pop();
            best.push(current);
        }
        const auto value = axis(q, y), split = axis(item.p, y);
        const bool left = value <= split;
        if (left) search(l, mid, !y, q, k, best);
        else search(mid + 1, r, !y, q, k, best);

        // An equal distance may still improve the original index tie-breaker.
        if (best.size() < k || detail::axis_distance(value, split) <= best.top().first) {
            if (left) search(mid + 1, r, !y, q, k, best);
            else search(l, mid, !y, q, k, best);
        }
    }

    void collect(std::size_t l, std::size_t r, bool y, point lo, point hi,
                 std::vector<std::size_t>& out) const {
        if (l == r) return;
        const auto mid = l + (r - l) / 2;
        const auto& item = data_[mid];
        const auto p = item.p;
        if (lo.x <= p.x && p.x <= hi.x && lo.y <= p.y && p.y <= hi.y) out.push_back(item.id);
        if (axis(lo, y) <= axis(p, y)) collect(l, mid, !y, lo, hi, out);
        if (axis(hi, y) >= axis(p, y)) collect(mid + 1, r, !y, lo, hi, out);
    }

public:
    explicit kd_tree(const std::vector<point>& points) : data_(detail::indexed(points)) {
        partition(0, size(), false);
    }

    std::size_t size() const noexcept { return data_.size(); }

    result<std::size_t> nearest(point q) const {
        if (data_.empty()) return errc::not_found;
        heap best;
        search(0, size(), false, q, 1, best);
        return best.top().second;
    }

    std::vector<std::size_t> k_nearest(point q, std::size_t k) const {
        if (!k) return {};
        heap best;
        search(0, size(), false, q, k, best);
        std::vector<std::size_t> out(best.size());
        while (!best.empty()) {
            out[best.size() - 1] = best.top().second;
            best.pop();
        }
        return out;
    }

    // Both corners are inclusive. Return the original IDs in increasing order.
    result<std::vector<std::size_t>> in_box(point lo, point hi) const {
        if (lo.x > hi.x || lo.y > hi.y) return errc::invalid_argument;
        std::vector<std::size_t> out;
        collect(0, size(), false, lo, hi, out);
        std::sort(out.begin(), out.end());
        return out;
    }
};

// Sweep in x order and examine active points in both directions from q.y.
// Stop as soon as the y distance alone exceeds the best distance.
inline result<std::pair<std::size_t, std::size_t>> closest_pair(const std::vector<point>& points) {
    if (points.size() < 2) return errc::not_found;
    using ids = std::pair<std::size_t, std::size_t>;
    auto data = detail::indexed(points);
    std::sort(data.begin(), data.end(), [](const auto& a, const auto& b) {
        return a.p != b.p ? a.p < b.p : a.id < b.id;
    });
    ids pair{0, 1};
    auto best = detail::distance_key(points[0], points[1]);
    auto consider = [&](std::size_t a, std::size_t b) {
        const auto key = detail::distance_key(points[a], points[b]);
        const ids indices = std::minmax(a, b);
        if (key < best || (key == best && indices < pair)) {
            best = key;
            pair = indices;
        }
    };
    // A group of identical points could otherwise make the sweep quadratic.
    for (std::size_t i = 1; i < data.size(); ++i)
        if (data[i].p == data[i - 1].p) consider(data[i - 1].id, data[i].id);
    if (best == detail::squared{}) return pair;

    std::set<std::pair<std::int32_t, std::size_t>> active;
    std::size_t first = 0;
    for (const auto& item : data) {
        const auto q = item.p;
        while (detail::axis_distance(q.x, data[first].p.x) > best) {
            active.erase({data[first].p.y, data[first].id});
            ++first;
        }
        auto mid = active.lower_bound({q.y, 0});
        for (auto it = mid; it != active.end(); ++it) {
            if (detail::axis_distance(q.y, it->first) > best) break;
            consider(item.id, it->second);
        }
        while (mid != active.begin()) {
            --mid;
            if (detail::axis_distance(q.y, mid->first) > best) break;
            consider(item.id, mid->second);
        }
        active.emplace(q.y, item.id);
    }
    return pair;
}

} // namespace cpx::spatial
