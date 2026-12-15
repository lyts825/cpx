#pragma once

#include <cpx/ds.hpp>
#include <cpx/number.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <numeric>
#include <optional>
#include <queue>
#include <utility>
#include <vector>

namespace cpx::graph {

enum class kind { directed, undirected };

struct edge {
    std::size_t from, to;
    std::int64_t weight;
};

struct arc {
    std::size_t to, edge_id;
};

class adjacency_list {
    kind kind_;
    std::vector<edge> edges_;
    std::vector<std::vector<arc>> outgoing_;

public:
    explicit adjacency_list(std::size_t vertices, kind type = kind::directed)
        : kind_(type), outgoing_(vertices) {}

    std::size_t size() const noexcept { return outgoing_.size(); }
    bool directed() const noexcept { return kind_ == kind::directed; }
    const std::vector<edge>& edges() const noexcept { return edges_; }
    const std::vector<std::vector<arc>>& outgoing() const noexcept { return outgoing_; }

    // The edge ID is its insertion index. Two directions share one ID.
    result<std::size_t> add_edge(std::size_t from, std::size_t to, std::int64_t weight = 1) {
        if (from >= size() || to >= size()) return errc::invalid_argument;
        const auto id = edges_.size();
        edges_.push_back({from, to, weight});
        outgoing_[from].push_back({to, id});
        if (!directed() && from != to) outgoing_[to].push_back({from, id});
        return id;
    }
};

inline result<std::vector<std::size_t>> bfs(const adjacency_list& g, std::size_t start) {
    if (start >= g.size()) return errc::invalid_argument;
    std::vector<std::size_t> order{start};
    std::vector<bool> seen(g.size());
    seen[start] = true;
    for (std::size_t i = 0; i < order.size(); ++i) {
        for (auto a : g.outgoing()[order[i]]) {
            if (seen[a.to]) continue;
            seen[a.to] = true;
            order.push_back(a.to);
        }
    }
    return order;
}

namespace detail {

// Keep the next neighbor in each frame to preserve recursive DFS order.
inline void walk(const adjacency_list& g, std::size_t start, std::vector<bool>& seen,
                 std::vector<std::size_t>& order, bool postorder) {
    struct frame { std::size_t vertex, next; };
    std::vector<frame> stack{{start, 0}};
    seen[start] = true;
    if (!postorder) order.push_back(start);
    while (!stack.empty()) {
        auto& f = stack.back();
        const auto& row = g.outgoing()[f.vertex];
        if (f.next == row.size()) {
            if (postorder) order.push_back(f.vertex);
            stack.pop_back();
            continue;
        }
        const auto v = row[f.next++].to;
        if (seen[v]) continue;
        seen[v] = true;
        if (!postorder) order.push_back(v);
        stack.push_back({v, 0});
    }
}

} // namespace detail

inline result<std::vector<std::size_t>> dfs(const adjacency_list& g, std::size_t start) {
    if (start >= g.size()) return errc::invalid_argument;
    std::vector<std::size_t> order;
    std::vector<bool> seen(g.size());
    detail::walk(g, start, seen, order, false);
    return order;
}

inline result<std::vector<std::size_t>> topological_sort(const adjacency_list& g) {
    if (!g.directed()) return errc::invalid_argument;
    std::vector<std::size_t> degree(g.size()), order;
    for (const auto& e : g.edges()) ++degree[e.to];
    std::priority_queue<std::size_t, std::vector<std::size_t>, std::greater<>> ready;
    for (std::size_t v = 0; v < g.size(); ++v)
        if (!degree[v]) ready.push(v);
    while (!ready.empty()) {
        auto v = ready.top();
        ready.pop();
        order.push_back(v);
        for (auto a : g.outgoing()[v])
            if (!--degree[a.to]) ready.push(a.to);
    }
    if (order.size() != g.size()) return errc::invalid_data;
    return order;
}

struct partition {
    std::size_t count = 0;
    std::vector<std::size_t> label;
};

// Kosaraju's algorithm. On undirected graphs these are connected components.
inline partition strongly_connected_components(const adjacency_list& g) {
    const auto n = g.size();
    std::vector<std::size_t> finish;
    std::vector<bool> seen(n);
    std::vector<std::vector<std::size_t>> incoming(n);
    for (std::size_t v = 0; v < n; ++v) {
        if (!seen[v]) detail::walk(g, v, seen, finish, true);
        for (auto a : g.outgoing()[v]) incoming[a.to].push_back(v);
    }

    partition out;
    out.label.assign(n, n);
    std::vector<std::size_t> stack;
    for (auto it = finish.rbegin(); it != finish.rend(); ++it) {
        if (out.label[*it] != n) continue;
        stack.push_back(*it);
        out.label[*it] = out.count;
        while (!stack.empty()) {
            auto v = stack.back();
            stack.pop_back();
            for (auto u : incoming[v]) {
                if (out.label[u] != n) continue;
                out.label[u] = out.count;
                stack.push_back(u);
            }
        }
        ++out.count;
    }
    return out;
}

struct shortest_paths {
    std::size_t source;
    std::vector<std::optional<std::int64_t>> distance;
    std::vector<std::size_t> parent;

    result<std::vector<std::size_t>> path_to(std::size_t v) const {
        if (v >= distance.size()) return errc::invalid_argument;
        if (!distance[v]) return errc::not_found;
        std::vector<std::size_t> path;
        while (v != source) {
            if (v >= parent.size() || path.size() >= distance.size()) return errc::invalid_data;
            path.push_back(v);
            v = parent[v];
        }
        path.push_back(source);
        std::reverse(path.begin(), path.end());
        return path;
    }
};

namespace detail {

class relaxation {
    std::vector<bool> overflow_;

public:
    shortest_paths paths;

    relaxation(std::size_t n, std::size_t source) : overflow_(n), paths{source, {}, {}} {
        paths.distance.resize(n);
        paths.parent.assign(n, n);
        paths.distance[source] = 0;
        paths.parent[source] = source;
    }

    result<bool> update(std::size_t u, std::size_t v, std::int64_t weight) {
        auto candidate = number::checked_add(*paths.distance[u], weight);
        if (!candidate) {
            if (weight < 0) return candidate.error();
            // A positive overflow may be superseded by a representable path.
            overflow_[v] = true;
            return false;
        }
        if (paths.distance[v] && *paths.distance[v] <= *candidate) return false;
        paths.distance[v] = *candidate;
        paths.parent[v] = u;
        return true;
    }

    result<shortest_paths> finish() {
        for (std::size_t v = 0; v < overflow_.size(); ++v)
            if (overflow_[v] && !paths.distance[v]) return errc::too_large;
        return std::move(paths);
    }
};

} // namespace detail

inline result<shortest_paths> dijkstra(const adjacency_list& g, std::size_t source) {
    if (source >= g.size()) return errc::invalid_argument;
    for (const auto& e : g.edges())
        if (e.weight < 0) return errc::invalid_argument;

    detail::relaxation work(g.size(), source);
    ds::indexed_heap<std::int64_t> pending(g.size());
    (void)pending.set(source, 0);
    while (auto item = pending.pop()) {
        const auto v = item->id;
        for (auto a : g.outgoing()[v]) {
            auto changed = work.update(v, a.to, g.edges()[a.edge_id].weight);
            if (!changed) return changed.error();
            if (*changed) (void)pending.set(a.to, *work.paths.distance[a.to]);
        }
    }
    return work.finish();
}

inline result<shortest_paths> bellman_ford(const adjacency_list& g, std::size_t source) {
    if (source >= g.size()) return errc::invalid_argument;
    detail::relaxation work(g.size(), source);
    for (std::size_t pass = 0; pass < g.size(); ++pass) {
        bool improved = false;
        for (std::size_t v = 0; v < g.size(); ++v) {
            if (!work.paths.distance[v]) continue;
            for (auto a : g.outgoing()[v]) {
                auto changed = work.update(v, a.to, g.edges()[a.edge_id].weight);
                if (!changed) return changed.error();
                if (*changed) improved = true;
            }
        }
        if (!improved) return work.finish();
    }
    return errc::invalid_data; // A reachable negative cycle.
}

struct spanning_forest {
    std::int64_t weight = 0;
    std::size_t components = 0;
    std::vector<std::size_t> edge_ids;
};

inline result<spanning_forest> kruskal(const adjacency_list& g) {
    if (g.directed()) return errc::invalid_argument;
    const auto& edges = g.edges();
    std::vector<std::size_t> order(edges.size());
    std::iota(order.begin(), order.end(), std::size_t{0});
    std::sort(order.begin(), order.end(), [&](std::size_t a, std::size_t b) {
        if (edges[a].weight == edges[b].weight) return a < b;
        return edges[a].weight < edges[b].weight;
    });
    ds::disjoint_set sets(g.size());
    spanning_forest out;
    for (auto id : order) {
        const auto& e = edges[id];
        if (!*sets.unite(e.from, e.to)) continue;
        auto total = number::checked_add(out.weight, e.weight);
        if (!total) return total.error();
        out.weight = *total;
        out.edge_ids.push_back(id);
    }
    out.components = sets.components();
    return out;
}

struct flow_result {
    std::int64_t value = 0;
    std::vector<std::int64_t> edge_flow;
    std::vector<bool> source_side;
};

// Edmonds-Karp. Each input edge has its own pair of residual arcs, even
// when parallel or antiparallel edges occur. The graph is never modified.
inline result<flow_result> max_flow(const adjacency_list& g, std::size_t source,
                                    std::size_t sink) {
    if (!g.directed() || source >= g.size() || sink >= g.size() || source == sink)
        return errc::invalid_argument;

    struct residual_arc { std::size_t to; std::int64_t capacity; };
    std::vector<residual_arc> residual;
    if (g.edges().size() > residual.max_size() / 2) return errc::too_large;
    residual.reserve(g.edges().size() * 2);
    std::vector<std::vector<std::size_t>> adj(g.size());
    for (const auto& e : g.edges()) {
        if (e.weight < 0) return errc::invalid_argument;
        adj[e.from].push_back(residual.size());
        residual.push_back({e.to, e.weight});
        adj[e.to].push_back(residual.size());
        residual.push_back({e.from, 0});
    }

    std::vector<std::size_t> queue, parent(g.size());
    flow_result out;
    for (;;) {
        out.source_side.assign(g.size(), false);
        out.source_side[source] = true;
        queue.clear();
        queue.push_back(source);
        for (std::size_t i = 0; i < queue.size() && !out.source_side[sink]; ++i) {
            for (auto id : adj[queue[i]]) {
                const auto& a = residual[id];
                if (!a.capacity || out.source_side[a.to]) continue;
                out.source_side[a.to] = true;
                parent[a.to] = id;
                queue.push_back(a.to);
            }
        }
        if (!out.source_side[sink]) break;

        auto amount = (std::numeric_limits<std::int64_t>::max)();
        for (auto v = sink; v != source; v = residual[parent[v] ^ 1].to)
            amount = (std::min)(amount, residual[parent[v]].capacity);
        auto total = number::checked_add(out.value, amount);
        if (!total) return total.error();
        out.value = *total;
        for (auto v = sink; v != source; v = residual[parent[v] ^ 1].to) {
            residual[parent[v]].capacity -= amount;
            residual[parent[v] ^ 1].capacity += amount;
        }
    }
    for (std::size_t i = 1; i < residual.size(); i += 2)
        out.edge_flow.push_back(residual[i].capacity);
    return out;
}

} // namespace cpx::graph
