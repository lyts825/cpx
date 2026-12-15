#pragma once

#include <cpx/ds.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <optional>
#include <vector>

namespace cpx::grid {

struct cell {
    std::size_t row, column;
    friend bool operator==(cell a, cell b) { return a.row == b.row && a.column == b.column; }
    friend bool operator!=(cell a, cell b) { return !(a == b); }
};

struct path {
    std::int64_t cost;
    std::vector<cell> cells;
};

using labels = std::vector<std::vector<std::optional<std::size_t>>>;

struct regions {
    labels id;
    std::vector<std::size_t> sizes;
};

// Rectangular grid. -1 is blocked. Other costs are charged on entry, so the
// start is free. All algorithms use the same four orthogonal neighbors.
class cost_map {
    using cost_type = std::int64_t;
    using score = std::uint64_t;
    static constexpr score overflow = score{1} << 63;
    std::vector<cost_type> cost_;
    std::size_t width_ = 0;
    score floor_ = overflow;
    cost_map() = default;

    std::size_t index(cell p) const { return p.row * width_ + p.column; }
    cell at(std::size_t i) const { return {i / width_, i % width_}; }

    template<class Visit>
    void neighbors(std::size_t i, Visit visit) const {
        auto emit = [&](std::size_t v) { if (cost_[v] >= 0) visit(v); };
        if (i >= width_) emit(i - width_);
        if (i % width_) emit(i - 1);
        if (i % width_ + 1 < width_) emit(i + 1);
        if (i < cost_.size() - width_) emit(i + width_);
    }

    // Cap priorities above INT64_MAX. Oversized routes are still explored
    // last, distinguishing an unreachable destination from an expensive one.
    score priority(cell p, cell goal, score distance) const {
        auto diff = [](std::size_t a, std::size_t b) { return a < b ? b - a : a - b; };
        const auto steps = diff(p.row, goal.row) + diff(p.column, goal.column);
        if (steps && floor_ > (overflow - distance) / steps) return overflow;
        return distance + floor_ * steps;
    }

    labels blank() const {
        return labels(rows(), std::vector<std::optional<std::size_t>>(width_));
    }

public:
    static result<cost_map> build(const std::vector<std::vector<cost_type>>& costs) {
        if (costs.empty() || costs.front().empty()) return errc::invalid_argument;
        cost_map out;
        out.width_ = costs.front().size();
        if (costs.size() > out.cost_.max_size() / out.width_) return errc::too_large;
        for (const auto& row : costs) {
            if (row.size() != out.width_) return errc::invalid_argument;
            for (auto c : row) {
                if (c < -1) return errc::invalid_argument;
                if (c >= 0) out.floor_ = (std::min)(out.floor_, static_cast<score>(c));
            }
        }
        out.cost_.reserve(costs.size() * out.width_);
        for (const auto& row : costs) out.cost_.insert(out.cost_.end(), row.begin(), row.end());
        return out;
    }

    std::size_t rows() const noexcept { return cost_.size() / width_; }
    std::size_t columns() const noexcept { return width_; }

    bool walkable(cell p) const {
        return p.row < rows() && p.column < width_ && cost_[index(p)] >= 0;
    }

    regions components() const {
        regions out{blank(), {}};
        std::vector<std::size_t> queue;
        for (std::size_t i = 0; i < cost_.size(); ++i) {
            auto p = at(i);
            if (cost_[i] < 0 || out.id[p.row][p.column]) continue;
            const auto id = out.sizes.size();
            out.id[p.row][p.column] = id;
            queue.clear();
            queue.push_back(i);
            for (std::size_t k = 0; k < queue.size(); ++k) {
                neighbors(queue[k], [&](std::size_t v) {
                    auto q = at(v);
                    auto& label = out.id[q.row][q.column];
                    if (label) return;
                    label = id;
                    queue.push_back(v);
                });
            }
            out.sizes.push_back(queue.size());
        }
        return out;
    }

    // Unweighted distance to the closest source. Obstacles and unreachable
    // cells have no value. Duplicate sources are accepted.
    result<labels> distances(const std::vector<cell>& sources) const {
        if (sources.empty()) return errc::invalid_argument;
        for (auto p : sources)
            if (!walkable(p)) return errc::invalid_argument;
        auto out = blank();
        std::vector<std::size_t> queue;
        for (auto p : sources) {
            auto& value = out[p.row][p.column];
            if (value) continue;
            value = 0;
            queue.push_back(index(p));
        }
        for (std::size_t k = 0; k < queue.size(); ++k) {
            auto p = at(queue[k]);
            neighbors(queue[k], [&](std::size_t v) {
                auto q = at(v);
                auto& value = out[q.row][q.column];
                if (value) return;
                value = *out[p.row][p.column] + 1;
                queue.push_back(v);
            });
        }
        return out;
    }

    // A* with a Manhattan lower bound. A zero-cost cell makes the heuristic
    // zero, which reduces the search to Dijkstra's algorithm.
    result<path> shortest_path(cell start, cell goal) const {
        if (!walkable(start) || !walkable(goal)) return errc::invalid_argument;
        const auto source = index(start), target = index(goal);
        std::vector<score> distance(cost_.size(), overflow + 1);
        std::vector<std::size_t> parent(cost_.size());
        ds::indexed_heap<score> open(cost_.size());
        distance[source] = 0;
        (void)open.set(source, priority(start, goal, 0));
        while (auto current = open.pop()) {
            const auto u = current->id;
            if (u == target) {
                if (distance[u] == overflow) return errc::too_large;
                path out{static_cast<cost_type>(distance[u]), {}};
                for (auto v = u; v != source; v = parent[v]) out.cells.push_back(at(v));
                out.cells.push_back(start);
                std::reverse(out.cells.begin(), out.cells.end());
                return out;
            }
            neighbors(u, [&](std::size_t v) {
                const auto cost = (std::min)(overflow, distance[u] + static_cast<score>(cost_[v]));
                if (cost >= distance[v]) return;
                const auto bound = priority(at(v), goal, cost);
                // Once the lower bound is out of range, only reachability
                // matters. Smaller over-limit routes must not reopen v.
                const auto next = bound == overflow ? overflow : cost;
                if (next >= distance[v]) return;
                distance[v] = next;
                parent[v] = u;
                (void)open.set(v, bound);
            });
        }
        return errc::not_found;
    }
};

} // namespace cpx::grid
