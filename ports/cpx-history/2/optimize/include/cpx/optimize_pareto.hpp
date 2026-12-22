#pragma once

#include <cpx/optimize_genetic.hpp>

namespace cpx::optimize {

struct nsga_options {
    std::vector<goal> directions{goal::minimize, goal::minimize};
    std::uint64_t seed = 0;
    std::size_t max_evaluations = 10'000;
    std::size_t max_cells = 1'000'000;
    std::size_t population = 64;
    double crossover_rate = 0.9;
    double mutation_rate = 0.3;
    double mutation_step = 0.15; // Continuous variables only.
};

template<class State>
struct pareto_choice {
    State state;
    point values;
    std::size_t evaluation;
};

template<class State>
struct pareto_solution {
    std::vector<pareto_choice<State>> front;
    std::size_t evaluations = 0, iterations = 0;
    stop_reason reason = stop_reason::budget;
};

namespace detail {

using score_rows = std::vector<const point*>;

inline bool valid_goals(const std::vector<goal>& goals) {
    return goals.size() >= 2 && std::all_of(goals.begin(), goals.end(), [](goal g) {
        return g == goal::minimize || g == goal::maximize;
    });
}

inline bool valid_row(const point& values, const std::vector<goal>& goals) {
    return values.size() == goals.size() &&
           std::all_of(values.begin(), values.end(), [](double v) { return std::isfinite(v); });
}

inline bool preferred(double a, double b, goal direction) {
    return direction == goal::minimize ? a < b : a > b;
}

inline bool dominates(const point& a, const point& b, const std::vector<goal>& goals) {
    bool strict = false;
    for (std::size_t j = 0; j < goals.size(); ++j) {
        if (preferred(b[j], a[j], goals[j])) return false;
        strict |= a[j] != b[j];
    }
    return strict;
}

// Every dominator precedes its dominated rows, even with mixed directions.
inline permutation score_order(const score_rows& rows, const std::vector<goal>& goals) {
    permutation order(rows.size());
    std::iota(order.begin(), order.end(), std::size_t{0});
    std::sort(order.begin(), order.end(), [&](std::size_t i, std::size_t k) {
        const auto& a = *rows[i];
        const auto& b = *rows[k];
        for (std::size_t j = 0; j < goals.size(); ++j)
            if (a[j] != b[j]) return preferred(a[j], b[j], goals[j]);
        return i < k;
    });
    return order;
}

inline permutation front_indices(const score_rows& rows, const std::vector<goal>& goals) {
    permutation front;
    for (auto i : score_order(rows, goals)) {
        const auto& v = *rows[i];
        if (!front.empty()) {
            const auto& last = *rows[front.back()];
            if (v == last) continue;
            // In two dimensions the second score must strictly improve.
            if (goals.size() == 2) {
                if (!preferred(v[1], last[1], goals[1])) continue;
            } else if (std::any_of(front.begin(), front.end(), [&](std::size_t k) {
                return dominates(*rows[k], v, goals);
            })) continue;
        }
        front.push_back(i);
    }
    return front;
}

struct pareto_rank {
    std::size_t layer = 0;
    double distance = 0;
    bool better(const pareto_rank& other) const {
        return layer == other.layer ? distance > other.distance : layer < other.layer;
    }
};

// Rank by successive non-dominated layers without a quadratic adjacency
// table. Count a repeated objective vector once for crowding distance.
inline std::vector<pareto_rank> rank_population(const score_rows& rows, const std::vector<goal>& goals) {
    std::vector<pareto_rank> rank(rows.size());
    std::vector<permutation> layers;
    const auto ordered = score_order(rows, goals);
    for (std::size_t i = 0; i < ordered.size(); ++i) {
        const auto k = ordered[i];
        if (i && *rows[ordered[i - 1]] == *rows[k]) {
            rank[k] = {rank[ordered[i - 1]].layer, -1};
            continue;
        }
        auto& layer = rank[k].layer;
        for (std::size_t j = 0; j < i; ++j) {
            const auto p = ordered[j];
            if (rank[p].layer >= layer && dominates(*rows[p], *rows[k], goals))
                layer = rank[p].layer + 1;
        }
        if (layer == layers.size()) layers.emplace_back();
        layers[layer].push_back(k);
    }
    const auto infinite = std::numeric_limits<double>::infinity();
    for (auto& front : layers) {
        if (front.size() <= 2) {
            for (auto i : front) rank[i].distance = infinite;
            continue;
        }
        for (std::size_t j = 0; j < goals.size(); ++j) {
            auto value = [&](std::size_t i) { return (*rows[i])[j]; };
            std::sort(front.begin(), front.end(), [&](auto a, auto b) {
                return value(a) == value(b) ? a < b : value(a) < value(b);
            });
            const double lo = value(front.front()), hi = value(front.back());
            if (lo == hi) continue;
            rank[front.front()].distance = rank[front.back()].distance = infinite;
            for (std::size_t i = 1; i + 1 < front.size(); ++i) {
                const double left = normalized({lo, hi, value(front[i - 1])});
                const double right = normalized({lo, hi, value(front[i + 1])});
                rank[front[i]].distance += right - left;
            }
        }
    }
    return rank;
}

template<class State>
using pareto_pool = std::vector<pareto_choice<State>>;

template<class State>
std::vector<pareto_rank> select_survivors(pareto_pool<State>& pool, const nsga_options& o) {
    score_rows rows;
    for (const auto& candidate : pool) rows.push_back(&candidate.values);
    auto rank = rank_population(rows, o.directions);
    permutation indices(pool.size());
    std::iota(indices.begin(), indices.end(), std::size_t{0});
    std::sort(indices.begin(), indices.end(), [&](auto a, auto b) {
        if (rank[a].better(rank[b])) return true;
        if (rank[b].better(rank[a])) return false;
        return pool[a].evaluation < pool[b].evaluation;
    });
    pareto_pool<State> next;
    std::vector<pareto_rank> selected;
    next.reserve(o.population);
    selected.reserve(o.population);
    for (std::size_t i = 0; i < o.population; ++i) {
        selected.push_back(rank[indices[i]]);
        next.push_back(std::move(pool[indices[i]]));
    }
    pool.swap(next);
    return selected;
}

// The reporting archive is separate from the bounded breeding population.
// Merge only the new evaluations, before truncating a generation.
template<class State>
result<void> archive_front(pareto_pool<State>& archive, const pareto_pool<State>& pool,
                           std::size_t first, std::size_t width, const nsga_options& o) {
    score_rows rows;
    if (pool.size() - first > rows.max_size() - archive.size()) return errc::too_large;
    rows.reserve(archive.size() + pool.size() - first);
    for (const auto& item : archive) rows.push_back(&item.values);
    for (std::size_t i = first; i < pool.size(); ++i) rows.push_back(&pool[i].values);
    const auto keep = front_indices(rows, o.directions);
    if (keep.size() > o.max_cells / width || keep.size() > archive.max_size()) return errc::too_large;
    pareto_pool<State> updated;
    updated.reserve(keep.size());
    for (auto i : keep) {
        if (i < archive.size()) updated.push_back(std::move(archive[i]));
        else updated.push_back(pool[first + (i - archive.size())]);
    }
    archive.swap(updated);
    return {};
}

inline bool valid_nsga(const nsga_options& o) {
    return valid_goals(o.directions) && o.population >= 2 && o.max_evaluations &&
           probability(o.crossover_rate) && probability(o.mutation_rate);
}

template<class State, class Objective, class Init, class Cross, class Mutate>
result<pareto_solution<State>> evolve_front(std::size_t length, Objective& objective, Init init,
                                            Cross cross, Mutate mutate, const nsga_options& o) {
    const auto width = (std::max)(length, o.directions.size());
    pareto_pool<State> pool;
    if (o.population > o.max_cells / width / 2 || o.population > pool.max_size() / 2)
        return errc::too_large;
    pareto_solution<State> answer;
    random_stream rng(o.seed);
    std::vector<pareto_rank> rank;
    auto select = [&]() -> const State& {
        const auto a = rng.index(o.population), b = rng.index(o.population);
        return pool[rank[b].better(rank[a]) ? b : a].state;
    };
    auto reproduce = [&]() {
        const auto& parent = select();
        State x = rng.unit() < o.crossover_rate ? cross(parent, select(), rng) : parent;
        if (rng.unit() < o.mutation_rate) mutate(x, rng);
        return x;
    };
    for (;;) {
        const auto first = pool.size();
        const auto count = (std::min)(o.population, o.max_evaluations - answer.evaluations);
        pool.reserve(first + count);
        for (std::size_t i = 0; i < count; ++i) {
            State x = first ? reproduce() : init(i, rng);
            result<point> scores = std::invoke(objective, std::as_const(x));
            if (!scores) return scores.error();
            if (!valid_row(*scores, o.directions)) return errc::invalid_data;
            pool.push_back({std::move(x), std::move(*scores), ++answer.evaluations});
        }
        auto saved = archive_front(answer.front, pool, first, width, o);
        if (!saved) return saved.error();
        if (answer.evaluations == o.max_evaluations) return answer;
        rank = select_survivors(pool, o);
        ++answer.iterations;
    }
}

} // namespace detail

// Return input indices ordered by the requested preferences. The first
// input wins a tie across every objective.
inline result<permutation> pareto_front(const std::vector<point>& scores, const std::vector<goal>& goals) {
    if (!detail::valid_goals(goals)) return errc::invalid_argument;
    detail::score_rows rows;
    rows.reserve(scores.size());
    for (const auto& v : scores) {
        if (!detail::valid_row(v, goals)) return errc::invalid_data;
        rows.push_back(&v);
    }
    return detail::front_indices(rows, goals);
}

template<class Objective>
result<pareto_solution<point>> nsga2(const box& domain, Objective&& objective, const nsga_options& o = {}) {
    if (!detail::valid_nsga(o) || !detail::probability(o.mutation_step)) return errc::invalid_argument;
    options limits;
    limits.max_cells = o.max_cells;
    detail::unit_box space(domain);
    auto initialized = space.initialize(limits);
    if (!initialized) return initialized.error();
    if (space.start.empty()) {
        if (o.directions.size() > o.max_cells) return errc::too_large;
        result<point> scores = std::invoke(objective, std::as_const(space.x));
        if (!scores) return scores.error();
        if (!detail::valid_row(*scores, o.directions)) return errc::invalid_data;
        pareto_solution<point> single;
        single.evaluations = 1;
        if (o.max_evaluations > 1) single.reason = stop_reason::converged;
        single.front.push_back({std::move(space.x), std::move(*scores), 1});
        return single;
    }
    detail::mapped_score<std::remove_reference_t<Objective>> mapped{space, objective};
    auto result = detail::evolve_front<point>(domain.size(), mapped, detail::real_population{space.start},
                                               detail::blend, detail::mutate_coordinate{o.mutation_step}, o);
    if (!result) return result.error();
    for (auto& item : result->front) item.state = space.expand(item.state);
    return result;
}

template<class Objective>
result<pareto_solution<binary>> binary_nsga2(std::size_t length, Objective&& objective,
                                             const nsga_options& o = {}) {
    if (!length || !detail::valid_nsga(o)) return errc::invalid_argument;
    if (length > binary{}.max_size()) return errc::too_large;
    auto init = [length](std::size_t i, random_stream& rng) {
        binary x(length, i == 1);
        if (i > 1)
            for (std::size_t j = 0; j < length; ++j) x[j] = rng.unit() < 0.5;
        return x;
    };
    return detail::evolve_front<binary>(length, objective, init, detail::uniform_child, detail::flip_bit, o);
}

} // namespace cpx::optimize
