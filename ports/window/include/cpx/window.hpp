#pragma once

#include <cpx/result.hpp>
#include <cpx/totals.hpp>
#include <cstddef>
#include <cstdint>
#include <deque>
#include <unordered_map>
#include <vector>

namespace cpx::window {

struct span {
    std::size_t first, last;
    std::size_t size() const noexcept { return last - first; }
};

template<class T>
result<std::vector<std::size_t>> distinct_counts(const std::vector<T>& values, std::size_t width) {
    if (!width || width > values.size()) return errc::invalid_argument;
    std::vector<std::size_t> counts;
    counts.reserve(values.size() - width + 1);
    std::unordered_map<T, std::size_t> freq;
    for (std::size_t i = 0; i < values.size(); ++i) {
        ++freq[values[i]];
        if (i >= width) {
            auto old = freq.find(values[i - width]);
            if (!--old->second) freq.erase(old);
        }
        if (i + 1 >= width) counts.push_back(freq.size());
    }
    return counts;
}

// Ties in all span queries go to the leftmost candidate.
template<class T>
span longest_at_most(const std::vector<T>& values, std::size_t distinct_limit) {
    span best{0, 0};
    std::unordered_map<T, std::size_t> freq;
    std::size_t left = 0;
    for (std::size_t i = 0; i < values.size(); ++i) {
        ++freq[values[i]];
        while (freq.size() > distinct_limit) {
            auto old = freq.find(values[left++]);
            if (!--old->second) freq.erase(old);
        }
        if (i + 1 - left > best.size()) best = {left, i + 1};
    }
    return best;
}

// Cover the full multiset of requirements, including repeated values.
template<class T>
result<span> minimum_cover(const std::vector<T>& values, const std::vector<T>& required) {
    if (required.empty()) return span{0, 0};
    if (required.size() > values.size()) return errc::not_found;
    struct counts { std::size_t wanted = 0, present = 0; };
    std::unordered_map<T, counts> tracked;
    for (const auto& key : required) ++tracked[key].wanted;
    std::size_t left = 0, missing = required.size();
    span best{0, 0};
    for (std::size_t i = 0; i < values.size(); ++i) {
        auto at = tracked.find(values[i]);
        if (at == tracked.end()) continue;
        if (++at->second.present <= at->second.wanted) --missing;
        while (!missing) {
            if (!best.size() || i + 1 - left < best.size()) best = {left, i + 1};
            auto old = tracked.find(values[left++]);
            if (old != tracked.end() && --old->second.present < old->second.wanted) ++missing;
        }
    }
    if (!best.size()) return errc::not_found;
    return best;
}

// Keep increasing prefix sums. A later, no larger prefix always produces
// at least as large a sum over a shorter interval.
inline result<span> shortest_sum_at_least(const std::vector<std::int64_t>& values,
                                         std::int64_t threshold) {
    struct entry { std::size_t pos; totals::accumulator sum; };
    std::deque<entry> pending{{0, {}}};
    totals::accumulator current;
    span best{0, 0};
    for (std::size_t i = 0; i < values.size(); ++i) {
        (void)current.add(values[i]);
        while (!pending.empty()) {
            auto needed = pending.front().sum;
            (void)needed.add(threshold);
            if (current < needed) break;
            auto first = pending.front().pos;
            if (!best.size() || i + 1 - first < best.size()) best = {first, i + 1};
            pending.pop_front();
        }
        while (!pending.empty() && !(pending.back().sum < current)) pending.pop_back();
        pending.push_back({i + 1, current});
    }
    if (!best.size()) return errc::not_found;
    return best;
}

} // namespace cpx::window
