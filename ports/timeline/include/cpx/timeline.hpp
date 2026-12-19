#pragma once

#include <cpx/collections.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <map>
#include <utility>
#include <vector>

namespace cpx::timeline {

enum class action { add, remove, connected, component_size, components };

struct event {
    action op;
    std::size_t a = 0, b = 0;
};

struct answer {
    std::size_t index; // Original event index.
    action op;
    std::size_t value; // 0 or 1 for connected, a count for the other queries.
};

// Offline undirected connectivity. Multiple copies of the same unordered
// edge stay active until the last copy is removed. Group lifetimes by query
// index so bursts of updates without queries use no segment tree entries.
inline result<std::vector<answer>> evaluate(std::size_t vertices, const std::vector<event>& events,
                                            std::size_t max_entries = 4'000'000) {
    using edge = std::pair<std::size_t, std::size_t>;
    struct active { std::size_t first = 0, copies = 0; };
    struct lifetime { std::size_t first, last; edge endpoints; };
    std::map<edge, active> live;
    std::vector<lifetime> runs;
    std::vector<answer> out;

    for (std::size_t i = 0; i < events.size(); ++i) {
        const auto [op, a, b] = events[i];
        if (op == action::components) {
            out.push_back({i, op, 0});
            continue;
        }
        if (a >= vertices || (op != action::component_size && b >= vertices))
            return errc::invalid_argument;
        if (op == action::connected || op == action::component_size) {
            out.push_back({i, op, 0});
            continue;
        }
        const edge e = std::minmax(a, b);
        if (op == action::add) {
            auto& info = live[e];
            if (!info.copies++) info.first = out.size();
        } else if (op == action::remove) {
            auto it = live.find(e);
            if (it == live.end()) return errc::invalid_data;
            if (!--it->second.copies) {
                if (it->second.first < out.size()) runs.push_back({it->second.first, out.size(), e});
                live.erase(it);
            }
        } else return errc::invalid_argument;
    }
    const auto n = out.size();
    if (!n) return out;
    if (vertices > std::vector<std::size_t>{}.max_size() ||
        n > std::vector<std::vector<edge>>{}.max_size() / 2) return errc::too_large;
    for (const auto& [e, info] : live)
        if (info.first < n) runs.push_back({info.first, n, e});

    // The n leaves at [n, 2*n) are query slots. The iterative cover works
    // for any n. Traversal order is immaterial since answers have fixed slots.
    std::vector<std::vector<edge>> tree(n * 2);
    std::size_t stored = 0;
    for (const auto& run : runs) {
        auto l = run.first + n, r = run.last + n;
        while (l < r) {
            if (l & 1) {
                if (stored == max_entries) return errc::too_large;
                ++stored;
                tree[l++].push_back(run.endpoints);
            }
            if (r & 1) {
                if (stored == max_entries) return errc::too_large;
                ++stored;
                tree[--r].push_back(run.endpoints);
            }
            l /= 2;
            r /= 2;
        }
    }
    collections::rollback_dsu groups(vertices);
    auto visit = [&](auto& self, std::size_t node) -> void {
        const auto snapshot = groups.snapshot();
        for (auto [a, b] : tree[node]) (void)groups.unite(a, b);
        if (node < n) {
            self(self, node * 2);
            self(self, node * 2 + 1);
        } else {
            auto& result = out[node - n];
            const auto& e = events[result.index];
            if (e.op == action::connected) result.value = *groups.connected(e.a, e.b);
            else if (e.op == action::component_size) result.value = *groups.component_size(e.a);
            else result.value = groups.components();
        }
        (void)groups.rollback(snapshot);
    };
    visit(visit, 1);
    return out;
}

} // namespace cpx::timeline
