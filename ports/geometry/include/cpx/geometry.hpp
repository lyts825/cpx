#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <vector>

namespace cpx::geometry {

struct point {
    std::int32_t x, y;

    friend bool operator==(point a, point b) { return a.x == b.x && a.y == b.y; }
    friend bool operator!=(point a, point b) { return !(a == b); }
    friend bool operator<(point a, point b) {
        return a.x != b.x ? a.x < b.x : a.y < b.y;
    }
};

namespace detail {

// For int32 coordinates a single x*y' - y*x' has magnitude at most
// 2^63 - 2^31. Accumulate signed terms in two unsigned words with carry.
// Even a polygon with size_t (32 or 64 bit) vertices fits in those words.
struct determinant {
    std::uint64_t high = 0, low = 0;

    void add_edge(point a, point b) {
        const std::int64_t term = std::int64_t{a.x} * b.y - std::int64_t{a.y} * b.x;
        const auto old = low;
        low += static_cast<std::uint64_t>(term);
        if (low < old) ++high;
        if (term < 0) --high;
    }

    int sign() const {
        if (high >> 63) return -1;
        return (high || low) ? 1 : 0;
    }

    long double magnitude() const {
        auto hi = high, lo = low;
        if (sign() < 0) {
            lo = ~lo + 1;
            hi = ~hi + (lo == 0);
        }
        return static_cast<long double>(hi) * 0x1p64L + static_cast<long double>(lo);
    }
};

inline bool in_box(point a, point b, point p) {
    return (std::min)(a.x, b.x) <= p.x && p.x <= (std::max)(a.x, b.x)
        && (std::min)(a.y, b.y) <= p.y && p.y <= (std::max)(a.y, b.y);
}

} // namespace detail

// +1 counterclockwise, -1 clockwise, 0 collinear. No floating-point tolerance.
inline int orientation(point a, point b, point c) {
    detail::determinant value;
    value.add_edge(a, b);
    value.add_edge(b, c);
    value.add_edge(c, a);
    return value.sign();
}

inline double distance(point a, point b) {
    return std::hypot(static_cast<double>(a.x) - b.x, static_cast<double>(a.y) - b.y);
}

inline bool on_segment(point a, point b, point p) {
    return detail::in_box(a, b, p) && orientation(a, b, p) == 0;
}

// Closed segments, including touching endpoints and zero-length segments.
inline bool segments_intersect(point a, point b, point c, point d) {
    const auto abc = orientation(a, b, c), abd = orientation(a, b, d);
    const auto cda = orientation(c, d, a), cdb = orientation(c, d, b);
    if (!abc && detail::in_box(a, b, c)) return true;
    if (!abd && detail::in_box(a, b, d)) return true;
    if (!cda && detail::in_box(c, d, a)) return true;
    if (!cdb && detail::in_box(c, d, b)) return true;
    return abc * abd < 0 && cda * cdb < 0;
}

// Counterclockwise, from the lexicographically smallest point. No repeated
// endpoint. Collinear boundary runs contribute only their two extremes.
inline std::vector<point> convex_hull(std::vector<point> points) {
    std::sort(points.begin(), points.end());
    points.erase(std::unique(points.begin(), points.end()), points.end());
    if (points.size() <= 2) return points;

    std::vector<point> hull;
    auto append = [&](point p, std::size_t base) {
        while (hull.size() >= base + 2 && orientation(hull[hull.size() - 2], hull.back(), p) <= 0)
            hull.pop_back();
        hull.push_back(p);
    };
    for (auto p : points) append(p, 0);
    const auto base = hull.size() - 1;
    for (std::size_t i = points.size() - 1; i > 0; --i) append(points[i - 1], base);
    hull.pop_back();
    return hull;
}

inline long double polygon_area(const std::vector<point>& polygon) {
    if (polygon.size() < 3) return 0;
    detail::determinant sum;
    auto prev = polygon.back();
    for (auto p : polygon) {
        sum.add_edge(prev, p);
        prev = p;
    }
    return sum.magnitude() / 2;
}

enum class location { outside, boundary, inside };

// Even-odd rule. Include exactly one endpoint of a ray crossing at a vertex.
inline result<location> point_in_polygon(const std::vector<point>& polygon, point p) {
    if (polygon.size() < 3) return errc::invalid_argument;
    bool inside = false;
    auto a = polygon.back();
    for (auto b : polygon) {
        const auto turn = orientation(a, b, p);
        if (!turn && detail::in_box(a, b, p)) return location::boundary;
        if ((a.y > p.y) != (b.y > p.y) && (turn > 0) == (b.y > a.y))
            inside = !inside;
        a = b;
    }
    return inside ? location::inside : location::outside;
}

} // namespace cpx::geometry
