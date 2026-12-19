#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <queue>
#include <utility>
#include <vector>

namespace cpx::merge {

struct position {
    std::size_t run, index;
};

// Keep records in place and report their origins. The first equal key
// always comes from the earlier run, then the earlier row in that run.
template<class T, class Compare = std::less<>>
result<std::vector<position>> k_way(const std::vector<std::vector<T>>& runs, Compare before = {}) {
    std::vector<position> out;
    std::size_t count = 0;
    for (const auto& run : runs) {
        if (!std::is_sorted(run.begin(), run.end(), before)) return errc::invalid_argument;
        if (run.size() > out.max_size() - count) return errc::too_large;
        count += run.size();
    }
    out.reserve(count);
    auto later = [&](position x, position y) {
        const auto& a = runs[x.run][x.index];
        const auto& b = runs[y.run][y.index];
        if (before(b, a)) return true;
        if (before(a, b)) return false;
        return x.run > y.run;
    };
    std::priority_queue<position, std::vector<position>, decltype(later)> ready(later);
    for (std::size_t i = 0; i < runs.size(); ++i)
        if (!runs[i].empty()) ready.push({i, 0});
    while (!ready.empty()) {
        auto next = ready.top();
        ready.pop();
        out.push_back(next);
        if (++next.index < runs[next.run].size()) ready.push(next);
    }
    return out;
}

using pair_index = std::pair<std::size_t, std::size_t>;

// The output of a join can dwarf both inputs. Check the product for
// each equal-key group before emitting any of that group's matches.
template<class T, class Compare = std::less<>>
result<std::vector<pair_index>> inner_join(const std::vector<T>& left, const std::vector<T>& right,
                                           std::size_t limit = 1'000'000, Compare before = {}) {
    if (!std::is_sorted(left.begin(), left.end(), before) ||
        !std::is_sorted(right.begin(), right.end(), before)) return errc::invalid_argument;
    std::vector<pair_index> out;
    limit = (std::min)(limit, out.max_size());
    std::size_t i = 0, j = 0;
    while (i < left.size() && j < right.size()) {
        if (before(left[i], right[j])) { ++i; continue; }
        if (before(right[j], left[i])) { ++j; continue; }
        auto a = i + 1, b = j + 1;
        while (a < left.size() && !before(left[i], left[a])) ++a;
        while (b < right.size() && !before(right[j], right[b])) ++b;
        if (a - i > (limit - out.size()) / (b - j)) return errc::too_large;
        for (auto x = i; x < a; ++x)
            for (auto y = j; y < b; ++y) out.emplace_back(x, y);
        i = a;
        j = b;
    }
    return out;
}

struct step {
    std::size_t left, right;
    std::uint64_t weight;
};
struct plan {
    std::uint64_t cost = 0;
    std::vector<step> steps;
};

// Each merge costs the sum of the two sizes. Step i produces item n+i.
inline result<plan> optimal_plan(const std::vector<std::uint64_t>& sizes) {
    using entry = std::pair<std::uint64_t, std::size_t>;
    std::priority_queue<entry, std::vector<entry>, std::greater<>> q;
    for (std::size_t i = 0; i < sizes.size(); ++i) q.emplace(sizes[i], i);
    plan out;
    constexpr auto max_cost = (std::numeric_limits<std::uint64_t>::max)();
    while (q.size() > 1) {
        auto a = q.top();
        q.pop();
        auto b = q.top();
        q.pop();
        if (b.first > max_cost - a.first) return errc::too_large;
        const auto combined = a.first + b.first;
        if (combined > max_cost - out.cost) return errc::too_large;
        out.cost += combined;
        q.emplace(combined, sizes.size() + out.steps.size());
        out.steps.push_back({a.second, b.second, combined});
    }
    return out;
}

} // namespace cpx::merge
