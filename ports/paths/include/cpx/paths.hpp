#pragma once

#include <cpx/ds.hpp>
#include <cpx/graph.hpp>
#include <cpx/result.hpp>
#include <cpx/totals.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <optional>
#include <utility>
#include <vector>

namespace cpx::paths {

struct nearest_map {
    std::vector<std::optional<std::int64_t>> distance;
    std::vector<std::optional<std::size_t>> owner;
    std::vector<std::size_t> parent;

    result<std::vector<std::size_t>> path_to(std::size_t v) const {
        if (v >= owner.size()) return errc::invalid_argument;
        if (!owner[v]) return errc::not_found;
        const auto root = *owner[v];
        std::vector<std::size_t> path;
        for (;;) {
            if (v >= parent.size() || path.size() >= parent.size()) return errc::invalid_data;
            path.push_back(v);
            if (v == root) break;
            v = parent[v];
        }
        std::reverse(path.begin(), path.end());
        return path;
    }
};

// Distance and source ID form a single priority. This settles ties correctly
// even when a smaller source reaches another source along zero-cost edges.
inline result<nearest_map> multi_source(const graph::adjacency_list& g,
                                        const std::vector<std::size_t>& sources) {
    if (sources.empty()) return errc::invalid_argument;
    for (auto s : sources) if (s >= g.size()) return errc::invalid_argument;
    for (const auto& e : g.edges()) if (e.weight < 0) return errc::invalid_argument;
    using key = std::pair<std::uint64_t, std::size_t>;
    constexpr auto overflow = std::uint64_t{1} << 63;
    std::vector<key> best(g.size(), key{overflow + 1, g.size()});
    ds::indexed_heap<key> pending(g.size());
    nearest_map out;
    out.distance.resize(g.size());
    out.owner.resize(g.size());
    out.parent.resize(g.size(), g.size());
    for (auto s : sources) {
        best[s] = {0, s};
        out.parent[s] = s;
        (void)pending.set(s, best[s]);
    }
    while (auto item = pending.pop()) {
        const auto v = item->id;
        const auto [cost, root] = best[v];
        if (cost == overflow) return errc::too_large;
        out.distance[v] = static_cast<std::int64_t>(cost);
        out.owner[v] = root;
        for (auto arc : g.outgoing()[v]) {
            const auto w = static_cast<std::uint64_t>(g.edges()[arc.edge_id].weight);
            const key candidate{(std::min)(overflow, cost + w), root};
            if (candidate < best[arc.to]) {
                best[arc.to] = candidate;
                out.parent[arc.to] = v;
                (void)pending.set(arc.to, candidate);
            }
        }
    }
    return out;
}

namespace detail {

inline result<graph::shortest_paths> dag(const graph::adjacency_list& g,
                                         std::size_t source, bool longest) {
    if (source >= g.size()) return errc::invalid_argument;
    auto order = graph::topological_sort(g);
    if (!order) return order.error();
    graph::shortest_paths out{source, {}, {}};
    out.distance.resize(g.size());
    out.parent.resize(g.size(), g.size());
    out.parent[source] = source;
    std::vector<totals::accumulator> best(g.size());
    for (auto u : *order) {
        if (out.parent[u] == g.size()) continue;
        auto d = best[u].value();
        if (!d) return d.error();
        out.distance[u] = *d;
        for (auto arc : g.outgoing()[u]) {
            const auto v = arc.to;
            auto next = best[u];
            (void)next.add(g.edges()[arc.edge_id].weight);
            if (out.parent[v] == g.size() || (longest ? best[v] < next : next < best[v])) {
                best[v] = next;
                out.parent[v] = u;
            }
        }
    }
    return out;
}

} // namespace detail

inline result<graph::shortest_paths> dag_shortest(const graph::adjacency_list& g, std::size_t source) {
    return detail::dag(g, source, false);
}
inline result<graph::shortest_paths> dag_longest(const graph::adjacency_list& g, std::size_t source) {
    return detail::dag(g, source, true);
}

// Floyd-Warshall with three states per ordered pair. A negative cycle only
// invalidates queries that can reach it and then continue to the destination.
class all_pairs {
    enum class state { missing, finite, unbounded };
    struct entry {
        totals::accumulator cost;
        std::size_t next = 0;
        state status = state::missing;
    };
    std::size_t n_;
    std::vector<entry> map_;

    explicit all_pairs(std::size_t n) : n_(n), map_(n * n) {}
    entry& at(std::size_t i, std::size_t j) { return map_[i * n_ + j]; }
    const entry& at(std::size_t i, std::size_t j) const { return map_[i * n_ + j]; }

public:
    static result<all_pairs> build(const graph::adjacency_list& g, std::size_t max_vertices = 512) {
        const auto n = g.size();
        if (n > max_vertices || (n && n > std::vector<entry>{}.max_size() / n))
            return errc::too_large;
        all_pairs out(n);
        for (std::size_t i = 0; i < n; ++i) {
            out.at(i, i) = {totals::accumulator{}, i, state::finite};
            for (auto arc : g.outgoing()[i]) {
                auto& target = out.at(i, arc.to);
                totals::accumulator cost(g.edges()[arc.edge_id].weight);
                if (target.status == state::missing || cost < target.cost)
                    target = {cost, arc.to, state::finite};
            }
        }
        for (std::size_t k = 0; k < n; ++k) {
            const auto& diagonal = out.at(k, k);
            const bool cycle = diagonal.status == state::unbounded ||
                               diagonal.cost < totals::accumulator{};
            for (std::size_t i = 0; i < n; ++i) {
                const auto& a = out.at(i, k);
                if (a.status == state::missing) continue;
                for (std::size_t j = 0; j < n; ++j) {
                    const auto& b = out.at(k, j);
                    auto& dest = out.at(i, j);
                    if (b.status == state::missing || dest.status == state::unbounded) continue;
                    if (cycle || a.status == state::unbounded || b.status == state::unbounded) {
                        dest.status = state::unbounded;
                        continue;
                    }
                    auto candidate = a.cost;
                    if (!candidate.add(b.cost)) return errc::too_large;
                    if (dest.status == state::missing || candidate < dest.cost)
                        dest = {candidate, a.next, state::finite};
                }
            }
        }
        return out;
    }

    std::size_t size() const noexcept { return map_.empty() ? 0 : n_; }
    result<std::int64_t> distance(std::size_t from, std::size_t to) const {
        if (from >= size() || to >= size()) return errc::invalid_argument;
        const auto& e = at(from, to);
        if (e.status == state::missing) return errc::not_found;
        if (e.status == state::unbounded) return errc::invalid_data;
        return e.cost.value();
    }
    result<std::vector<std::size_t>> path(std::size_t from, std::size_t to) const {
        auto cost = distance(from, to);
        if (!cost) return cost.error();
        std::vector<std::size_t> route{from};
        while (from != to) {
            if (route.size() >= size()) return errc::invalid_data;
            from = at(from, to).next;
            route.push_back(from);
        }
        return route;
    }
};

} // namespace cpx::paths
