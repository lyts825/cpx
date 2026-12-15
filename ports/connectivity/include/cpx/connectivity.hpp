#pragma once

#include <cpx/graph.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <deque>
#include <optional>
#include <utility>
#include <vector>

namespace cpx::connectivity {

struct cuts {
    std::vector<std::size_t> vertices, edge_ids;
};

// Iterative low-link traversal. Skip only the incoming edge ID: a second
// edge to the parent is a back edge, so neither parallel edge is a bridge.
inline result<cuts> cut_vertices_and_bridges(const graph::adjacency_list& g) {
    if (g.directed()) return errc::invalid_argument;
    const auto n = g.size(), m = g.edges().size();
    struct frame { std::size_t v, incoming, next = 0, children = 0; };
    std::vector<frame> stack;
    std::vector<std::size_t> time(n, n), low(n);
    std::vector<bool> cut(n), bridge(m);
    std::size_t clock = 0;
    for (std::size_t start = 0; start < n; ++start) {
        if (time[start] != n) continue;
        time[start] = low[start] = clock++;
        stack.push_back({start, m});
        while (!stack.empty()) {
            auto& f = stack.back();
            const auto v = f.v;
            const auto& row = g.outgoing()[v];
            if (f.next < row.size()) {
                const auto a = row[f.next++];
                if (a.edge_id == f.incoming) continue;
                if (time[a.to] != n) {
                    low[v] = (std::min)(low[v], time[a.to]);
                    continue;
                }
                ++f.children;
                time[a.to] = low[a.to] = clock++;
                stack.push_back({a.to, a.edge_id});
                continue;
            }

            const auto incoming = f.incoming;
            if (incoming == m) cut[v] = f.children > 1;
            stack.pop_back();
            if (stack.empty()) continue;
            const auto parent = stack.back().v;
            low[parent] = (std::min)(low[parent], low[v]);
            if (low[v] > time[parent]) bridge[incoming] = true;
            if (stack.back().incoming != m && low[v] >= time[parent]) cut[parent] = true;
        }
    }
    cuts out;
    for (std::size_t i = 0; i < n; ++i)
        if (cut[i]) out.vertices.push_back(i);
    for (std::size_t i = 0; i < m; ++i)
        if (bridge[i]) out.edge_ids.push_back(i);
    return out;
}

inline result<std::vector<unsigned char>> bipartite_coloring(const graph::adjacency_list& g) {
    if (g.directed()) return errc::invalid_argument;
    std::vector<unsigned char> colors(g.size(), 2);
    std::vector<std::size_t> queue;
    for (std::size_t i = 0; i < g.size(); ++i) {
        if (colors[i] != 2) continue;
        queue.clear();
        queue.push_back(i);
        colors[i] = 0;
        for (std::size_t k = 0; k < queue.size(); ++k) {
            const auto v = queue[k];
            for (auto a : g.outgoing()[v]) {
                if (colors[a.to] == colors[v]) return errc::invalid_data;
                if (colors[a.to] != 2) continue;
                colors[a.to] = static_cast<unsigned char>(1 - colors[v]);
                queue.push_back(a.to);
            }
        }
    }
    return colors;
}

// A zero-cost step goes to the front of the deque. Each vertex is finalized
// on the first pop, and extra entries for improved distances are skipped.
inline result<graph::shortest_paths> zero_one_bfs(const graph::adjacency_list& g,
                                                   std::size_t source) {
    if (source >= g.size()) return errc::invalid_argument;
    for (const auto& e : g.edges())
        if (e.weight != 0 && e.weight != 1) return errc::invalid_argument;

    graph::shortest_paths out{source, {}, {}};
    out.distance.resize(g.size());
    out.parent.assign(g.size(), g.size());
    out.distance[source] = 0;
    out.parent[source] = source;
    std::deque<std::size_t> pending{source};
    std::vector<bool> done(g.size());
    while (!pending.empty()) {
        auto v = pending.front();
        pending.pop_front();
        if (done[v]) continue;
        done[v] = true;
        for (auto a : g.outgoing()[v]) {
            const auto cost = g.edges()[a.edge_id].weight;
            const auto distance = *out.distance[v] + cost;
            if (out.distance[a.to] && *out.distance[a.to] <= distance) continue;
            out.distance[a.to] = distance;
            out.parent[a.to] = v;
            if (cost) pending.push_back(a.to);
            else pending.push_front(a.to);
        }
    }
    return out;
}

struct trail {
    std::vector<std::size_t> vertices, edge_ids;
};

// Consume each edge once with Hierholzer's algorithm. Isolated vertices
// do not matter unless the caller explicitly chooses one as the start.
inline result<trail> euler_trail(const graph::adjacency_list& g,
                                  std::optional<std::size_t> start = std::nullopt) {
    const auto n = g.size(), m = g.edges().size();
    if (start && *start >= n) return errc::invalid_argument;
    trail out;
    if (!m) {
        if (n) out.vertices.push_back(start.value_or(0));
        return out;
    }
    std::vector<std::size_t> degree(n), in(n);
    for (const auto& e : g.edges()) {
        ++degree[e.from];
        if (g.directed()) ++in[e.to];
        else ++degree[e.to];
    }
    auto root = start.value_or(g.edges().front().from);
    if (g.directed()) {
        auto source = n, sink = n;
        for (std::size_t v = 0; v < n; ++v) {
            if (degree[v] == in[v]) continue;
            if (degree[v] == in[v] + 1 && source == n) source = v;
            else if (in[v] == degree[v] + 1 && sink == n) sink = v;
            else return errc::not_found;
        }
        if (source != n) {
            if (start && *start != source) return errc::not_found;
            root = source;
        }
    } else {
        unsigned odd = 0;
        for (std::size_t v = 0; v < n; ++v) {
            if (!(degree[v] & 1)) continue;
            if (!odd && !start) root = v;
            if (++odd > 2) return errc::not_found;
        }
        if (odd && !(degree[root] & 1)) return errc::not_found;
    }

    std::vector<std::size_t> cursor(n);
    std::vector<bool> used(m);
    struct step { std::size_t vertex, edge_id; };
    std::vector<step> path{{root, m}};
    while (!path.empty()) {
        const auto current = path.back();
        const auto& row = g.outgoing()[current.vertex];
        auto& i = cursor[current.vertex];
        while (i < row.size() && used[row[i].edge_id]) ++i;
        if (i == row.size()) {
            out.vertices.push_back(current.vertex);
            if (current.edge_id != m) out.edge_ids.push_back(current.edge_id);
            path.pop_back();
        } else {
            const auto a = row[i++];
            used[a.edge_id] = true;
            path.push_back({a.to, a.edge_id});
        }
    }
    if (out.edge_ids.size() != m) return errc::not_found;
    std::reverse(out.vertices.begin(), out.vertices.end());
    std::reverse(out.edge_ids.begin(), out.edge_ids.end());
    return out;
}

} // namespace cpx::connectivity
