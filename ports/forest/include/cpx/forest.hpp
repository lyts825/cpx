#pragma once

#include <cpx/graph.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <utility>
#include <vector>

namespace cpx::forest {

struct segment {
    std::size_t first, last;
    bool reversed;
};

// Index an undirected forest without recursion. All intervals refer to
// order(), which visits each heavy child immediately after its parent.
class heavy_light {
    using indices = std::vector<std::size_t>;
    indices parent_, root_, depth_, count_, head_, pos_, order_;

    explicit heavy_light(std::size_t n)
        : parent_(n, n), root_(n), depth_(n), count_(n, 1), head_(n), pos_(n) {}

public:
    // At most one preferred root per component. Otherwise choose the
    // smallest vertex ID. Only topology matters, regardless of edge weights.
    static result<heavy_light> build(const graph::adjacency_list& g,
                                      const indices& roots = {}) {
        if (g.directed()) return errc::invalid_argument;
        const auto n = g.size();
        if (roots.size() > n) return errc::invalid_argument;
        heavy_light out(n);
        indices visit, incoming(n, g.edges().size()), heavy(n, n);
        for (std::size_t i = 0; i < roots.size() + n; ++i) {
            const bool preferred = i < roots.size();
            const auto root = preferred ? roots[i] : i - roots.size();
            if (root >= n) return errc::invalid_argument;
            if (out.parent_[root] != n) {
                if (preferred) return errc::invalid_argument;
                continue;
            }
            auto first = visit.size();
            out.parent_[root] = out.root_[root] = root;
            visit.push_back(root);
            for (auto k = first; k < visit.size(); ++k) {
                const auto v = visit[k];
                for (auto a : g.outgoing()[v]) {
                    if (a.edge_id == incoming[v]) continue;
                    if (out.parent_[a.to] != n) return errc::invalid_data;
                    incoming[a.to] = a.edge_id;
                    out.parent_[a.to] = v;
                    out.root_[a.to] = root;
                    out.depth_[a.to] = out.depth_[v] + 1;
                    visit.push_back(a.to);
                }
            }
        }
        for (auto it = visit.rbegin(); it != visit.rend(); ++it) {
            const auto v = *it, p = out.parent_[v];
            if (p == v) continue;
            out.count_[p] += out.count_[v];
            if (heavy[p] == n || out.count_[v] > out.count_[heavy[p]]) heavy[p] = v;
        }
        indices pending;
        for (auto root : visit) {
            if (out.parent_[root] != root) continue;
            pending.push_back(root);
            while (!pending.empty()) {
                const auto start = pending.back();
                pending.pop_back();
                for (auto v = start; v != n; v = heavy[v]) {
                    out.head_[v] = start;
                    out.pos_[v] = out.order_.size();
                    out.order_.push_back(v);
                    for (auto a : g.outgoing()[v])
                        if (a.to != out.parent_[v] && a.to != heavy[v]) pending.push_back(a.to);
                }
            }
        }
        return out;
    }

    std::size_t size() const noexcept { return order_.size(); }
    const indices& order() const noexcept { return order_; }
    result<std::size_t> position(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return pos_[v];
    }
    result<std::size_t> root(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return root_[v];
    }
    result<std::size_t> parent(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return parent_[v];
    }
    result<segment> subtree(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return segment{pos_[v], pos_[v] + count_[v], false};
    }
    result<std::size_t> lca(std::size_t a, std::size_t b) const {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        if (root_[a] != root_[b]) return errc::not_found;
        while (head_[a] != head_[b]) {
            if (depth_[head_[a]] < depth_[head_[b]]) std::swap(a, b);
            a = parent_[head_[a]];
        }
        return depth_[a] < depth_[b] ? a : b;
    }

    // Concatenate the segments in the returned order. For edge queries,
    // store each parent edge at its child and skip the common ancestor.
    result<std::vector<segment>> path(std::size_t a, std::size_t b, bool edges_only = false) const {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        if (root_[a] != root_[b]) return errc::not_found;
        std::vector<segment> up, down;
        while (head_[a] != head_[b]) {
            if (depth_[head_[a]] >= depth_[head_[b]]) {
                up.push_back({pos_[head_[a]], pos_[a] + 1, true});
                a = parent_[head_[a]];
            } else {
                down.push_back({pos_[head_[b]], pos_[b] + 1, false});
                b = parent_[head_[b]];
            }
        }
        const auto first = (std::min)(pos_[a], pos_[b]) + edges_only;
        const auto last = (std::max)(pos_[a], pos_[b]) + 1;
        if (first < last) up.push_back({first, last, pos_[a] > pos_[b]});
        up.insert(up.end(), down.rbegin(), down.rend());
        return up;
    }

    indices centroids() const {
        indices largest(size()), result;
        for (auto v : order_) {
            const auto p = parent_[v];
            if (v != p) largest[p] = (std::max)(largest[p], count_[v]);
        }
        for (std::size_t v = 0; v < size(); ++v) {
            const auto n = count_[root_[v]];
            if ((std::max)(largest[v], n - count_[v]) <= n / 2) result.push_back(v);
        }
        return result;
    }

    // Re-rooting from parent to child makes each vertex in the child's
    // subtree one hop closer and every other vertex one hop farther away.
    result<std::vector<std::uint64_t>> distance_sums() const {
        constexpr auto limit = (std::numeric_limits<std::uint64_t>::max)();
        std::vector<std::uint64_t> sums(size());
        for (auto v : order_) {
            auto& total = sums[root_[v]];
            if (depth_[v] > limit - total) return errc::too_large;
            total += depth_[v];
        }
        for (auto v : order_) {
            if (v == root_[v]) continue;
            const auto base = sums[parent_[v]] - count_[v];
            const auto outside = count_[root_[v]] - count_[v];
            if (outside > limit - base) return errc::too_large;
            sums[v] = base + outside;
        }
        return sums;
    }
};

} // namespace cpx::forest
