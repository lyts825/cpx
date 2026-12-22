#pragma once

#include <cpx/optimize_ants.hpp>
#include <numeric>

namespace cpx::optimize {

struct tabu_options : options {
    std::size_t tenure = 5;    // Number of subsequent rounds to forbid a move.
    std::size_t candidates = 0; // Zero visits every move, otherwise sample without replacement.
};

// Each move has a stable ID. Applying the same move twice should undo it.
// Tabu moves that beat the global record at the start of the round are admissible.
template<class State, class Objective, class Move>
result<solution<State>> tabu_search(State initial, std::size_t moves, Objective&& objective,
                                    Move&& apply, const tabu_options& o = {}) {
    static_assert(std::is_void_v<std::invoke_result_t<Move&, State&, std::size_t>>,
                  "apply must update the candidate in place and return void");
    if (!detail::valid(o) || !moves) return errc::invalid_argument;
    if (moves > o.max_cells || moves > permutation{}.max_size()) return errc::too_large;

    detail::search<State> run(o);
    auto first = run.evaluate(initial, objective);
    if (!first) return first.error();
    if (run.done()) return run.finish();

    random_stream rng(o.seed);
    permutation order(moves), last(moves);
    std::iota(order.begin(), order.end(), std::size_t{0});
    const auto count = o.candidates ? (std::min)(o.candidates, moves) : moves;
    while (!run.done()) {
        ++run.iterations;
        const double record = run.best_value();
        std::optional<State> next;
        std::size_t chosen = 0, blocked_since = 0;
        double best = 0;
        for (std::size_t i = 0; i < count; ++i) {
            std::swap(order[i], order[i + rng.index(moves - i)]);
            const auto id = order[i];
            State trial = initial;
            std::invoke(apply, trial, id);
            auto v = run.evaluate(trial, objective);
            if (!v) return v.error();
            if (run.done()) return run.finish();

            const bool tabu = last[id] && run.iterations - last[id] <= o.tenure;
            // If every sampled move is forbidden, release the oldest one.
            const auto since = tabu && !run.better(*v, record) ? last[id] : 0;
            if (!next || since < blocked_since || (since == blocked_since && run.better(*v, best))) {
                chosen = id;
                blocked_since = since;
                best = *v;
                next.emplace(std::move(trial));
            }
        }
        last[chosen] = run.iterations;
        initial = std::move(*next);
    }
    return run.finish();
}

template<class Objective>
result<solution<binary>> binary_tabu(binary initial, Objective&& objective, const tabu_options& o = {}) {
    const auto n = initial.size();
    auto flip = [](binary& x, std::size_t i) { x[i].flip(); };
    return tabu_search(std::move(initial), n, objective, flip, o);
}

template<class Objective>
result<solution<permutation>> permutation_tabu(permutation initial, Objective&& objective,
                                               const tabu_options& o = {}) {
    const auto n = initial.size();
    if (!detail::valid(o) || !n) return errc::invalid_argument;
    if (n > o.max_cells) return errc::too_large;
    std::vector<bool> seen(n);
    for (auto i : initial) {
        if (i >= n || seen[i]) return errc::invalid_argument;
        seen[i] = true;
    }
    if (n == 1) {
        detail::search<permutation> run(o);
        auto v = run.evaluate(initial, objective);
        if (!v) return v.error();
        return run.finish();
    }

    using pair = std::pair<std::size_t, std::size_t>;
    std::vector<pair> moves;
    const auto rows = n % 2 ? n : n / 2;
    const auto cols = n % 2 ? (n - 1) / 2 : n - 1;
    if (rows > (std::min)(o.max_cells, moves.max_size()) / cols) return errc::too_large;
    moves.reserve(rows * cols);
    for (std::size_t i = 0; i < n; ++i)
        for (std::size_t j = i + 1; j < n; ++j) moves.emplace_back(i, j);

    auto exchange = [&](permutation& x, std::size_t id) {
        const auto [i, j] = moves[id];
        std::swap(x[i], x[j]);
    };
    return tabu_search(std::move(initial), moves.size(), objective, exchange, o);
}

// Best-improvement 2-opt. The first vertex stays put. Evaluate the whole
// reversed tour: on a directed graph all internal arcs change direction.
inline result<solution<permutation>> two_opt(const cost_matrix& costs, permutation initial = {},
                                             const options& o = {}) {
    const auto n = costs.size();
    if (!detail::valid(o) || (!initial.empty() && initial.size() != n)) return errc::invalid_argument;
    auto info = detail::inspect_costs(costs, o);
    if (!info) return info.error();
    if (initial.empty()) {
        initial.resize(n);
        std::iota(initial.begin(), initial.end(), std::size_t{0});
    }
    auto cost = [&](const permutation& route) { return tour_cost(costs, route); };
    detail::search<permutation> run(o);
    auto v = run.evaluate(initial, cost);
    if (!v) return v.error();
    if (n < 3 || (n == 3 && info->symmetric)) return run.finish();
    while (!run.done()) {
        ++run.iterations;
        const double old = run.best_value();
        for (std::size_t i = 1; i + 1 < n; ++i) {
            for (std::size_t j = i + 1; j < n; ++j) {
                if (info->symmetric && i == 1 && j == n - 1) continue;
                std::reverse(initial.begin() + i, initial.begin() + j + 1);
                auto value = run.evaluate(initial, cost);
                if (!value) return value.error();
                if (run.done()) return run.finish();
                std::reverse(initial.begin() + i, initial.begin() + j + 1);
            }
        }
        if (!run.better(run.best_value(), old)) break;
        initial = *run.best();
    }
    return run.finish();
}

} // namespace cpx::optimize
