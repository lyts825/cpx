#pragma once

#include <cpx/graph.hpp>
#include <cpx/number.hpp>
#include <cpx/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <numeric>
#include <queue>
#include <tuple>
#include <utility>
#include <vector>

namespace cpx::schedule {

struct interval {
    std::int64_t start, end;
};

struct allocation {
    std::size_t count = 0;
    std::vector<std::size_t> room;
};

// Intervals are nonempty and half-open. Reuse the smallest free room ID.
inline result<allocation> assign_rooms(const std::vector<interval>& jobs) {
    for (auto x : jobs) if (x.start >= x.end) return errc::invalid_argument;
    std::vector<std::size_t> order(jobs.size());
    std::iota(order.begin(), order.end(), std::size_t{0});
    std::sort(order.begin(), order.end(), [&](auto a, auto b) {
        return std::tie(jobs[a].start, a) < std::tie(jobs[b].start, b);
    });
    using booking = std::pair<std::int64_t, std::size_t>;
    std::priority_queue<booking, std::vector<booking>, std::greater<>> busy;
    std::priority_queue<std::size_t, std::vector<std::size_t>, std::greater<>> ready;
    allocation out;
    out.room.resize(jobs.size());
    for (auto i : order) {
        while (!busy.empty() && busy.top().first <= jobs[i].start) {
            ready.push(busy.top().second);
            busy.pop();
        }
        if (ready.empty()) out.room[i] = out.count++;
        else {
            out.room[i] = ready.top();
            ready.pop();
        }
        busy.emplace(jobs[i].end, out.room[i]);
    }
    return out;
}

// Maximum number of compatible, equally valuable activities on one resource.
inline result<std::vector<std::size_t>> select_activities(const std::vector<interval>& jobs) {
    for (auto x : jobs) if (x.start >= x.end) return errc::invalid_argument;
    std::vector<std::size_t> order(jobs.size()), chosen;
    std::iota(order.begin(), order.end(), std::size_t{0});
    std::sort(order.begin(), order.end(), [&](auto a, auto b) {
        return std::tie(jobs[a].end, a) < std::tie(jobs[b].end, b);
    });
    for (auto i : order)
        if (chosen.empty() || jobs[chosen.back()].end <= jobs[i].start) chosen.push_back(i);
    return chosen;
}

struct dependency {
    std::size_t before, after;
    std::int64_t lag = 0;
};

struct analysis {
    std::int64_t finish = 0;
    std::vector<std::int64_t> earliest, latest, slack;
    std::vector<std::size_t> chain;
};

// Unlimited resources. Each edge constrains the successor to start at
// least lag ticks after its predecessor finishes. Times start at zero.
inline result<analysis> critical_path(const std::vector<std::int64_t>& duration,
                                      const std::vector<dependency>& dependencies) {
    for (auto d : duration) if (d < 0) return errc::invalid_argument;
    const auto n = duration.size();
    graph::adjacency_list g(n);
    for (auto edge : dependencies)
        if (edge.lag < 0 || !g.add_edge(edge.before, edge.after, edge.lag))
            return errc::invalid_argument;
    auto order = graph::topological_sort(g);
    if (!order) return order.error();

    analysis out;
    out.earliest.resize(n);
    out.latest.resize(n);
    out.slack.resize(n);
    std::vector<std::size_t> parent(n, n);
    auto end = n;
    for (auto v : *order) {
        auto done = number::checked_add(out.earliest[v], duration[v]);
        if (!done) return done.error();
        if (g.outgoing()[v].empty() && (*done > out.finish || (*done == out.finish && v < end))) {
            out.finish = *done;
            end = v;
        }
        for (auto a : g.outgoing()[v]) {
            const auto next = number::checked_add(*done, g.edges()[a.edge_id].weight);
            if (!next) return next.error();
            if (*next > out.earliest[a.to] || (*next == out.earliest[a.to] && v < parent[a.to])) {
                out.earliest[a.to] = *next;
                parent[a.to] = v;
            }
        }
    }
    for (auto v = end; v != n; v = parent[v]) out.chain.push_back(v);
    std::reverse(out.chain.begin(), out.chain.end());

    // The forward pass established a feasible schedule, so each subtraction
    // below is nonnegative and no greater than the project finish time.
    for (auto it = order->rbegin(); it != order->rend(); ++it) {
        const auto v = *it;
        auto deadline = out.finish;
        for (auto a : g.outgoing()[v])
            deadline = (std::min)(deadline, out.latest[a.to] - g.edges()[a.edge_id].weight);
        out.latest[v] = deadline - duration[v];
        out.slack[v] = out.latest[v] - out.earliest[v];
    }
    return out;
}

} // namespace cpx::schedule
