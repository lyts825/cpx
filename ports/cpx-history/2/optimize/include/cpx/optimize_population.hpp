#pragma once

#include <cpx/optimize_common.hpp>

namespace cpx::optimize {

struct differential_options : options {
    std::size_t population = 40;
    double weight = 0.8;
    double crossover_rate = 0.9;
};

struct swarm_options : options {
    std::size_t population = 32;
    double inertia = 0.729;
    double cognitive = 1.49445;
    double social = 1.49445;
    double max_speed = 0.2;
};

namespace detail {

template<class Objective>
result<void> initialize(std::vector<member>& group, search<point>& run, random_stream& rng,
                        const point& start, Objective& objective, std::size_t population,
                        const options& o) {
    if (!fits(population, start.size(), o) || population > group.max_size()) return errc::too_large;
    group.reserve((std::min)(population, o.max_evaluations));
    for (std::size_t i = 0; i < population; ++i) {
        point x = i ? random_point(start.size(), rng) : start;
        auto v = run.evaluate(x, objective);
        if (!v) return v.error();
        group.push_back({std::move(x), *v});
        if (run.done()) break;
    }
    return {};
}

} // namespace detail

// DE/rand/1/bin. Parents and the target are four different members.
// The forced component also participates when the crossover rate is zero.
template<class Objective>
result<solution<point>> differential_evolution(const box& domain, Objective&& objective,
                                               const differential_options& o = {}) {
    if (o.population < 4 || !(o.weight > 0 && o.weight <= 2) ||
        !detail::probability(o.crossover_rate)) return errc::invalid_argument;
    return detail::bounded(domain, objective, o, [&](const point& start, auto& score)
        -> result<solution<point>> {
        detail::search<point> run(o);
        random_stream rng(o.seed);
        std::vector<detail::member> group, next;
        auto status = detail::initialize(group, run, rng, start, score, o.population, o);
        if (!status) return status.error();
        if (run.done()) return run.finish();
        next.reserve(group.size());
        for (;;) {
            ++run.iterations;
            next.clear();
            for (std::size_t i = 0; i < group.size(); ++i) {
                std::size_t a, b, c;
                do { a = rng.index(group.size()); } while (a == i);
                do { b = rng.index(group.size()); } while (b == i || b == a);
                do { c = rng.index(group.size()); } while (c == i || c == a || c == b);
                auto trial = group[i].x;
                const auto forced = rng.index(trial.size());
                for (std::size_t j = 0; j < trial.size(); ++j) {
                    if (j != forced && rng.unit() >= o.crossover_rate) continue;
                    const auto delta = group[b].x[j] - group[c].x[j];
                    trial[j] = detail::fold(group[a].x[j] + o.weight * delta);
                }
                auto v = run.evaluate(trial, score);
                if (!v) return v.error();
                if (run.done()) return run.finish();
                if (run.better(group[i].value, *v)) next.push_back(group[i]);
                else next.push_back({std::move(trial), *v});
            }
            group.swap(next);
        }
    });
}

// Synchronous global-best PSO. Freeze the social attractor for each
// round so later particles do not see earlier particles' new positions.
template<class Objective>
result<solution<point>> particle_swarm(const box& domain, Objective&& objective,
                                       const swarm_options& o = {}) {
    if (o.population < 2 || !detail::probability(o.inertia) ||
        !(o.max_speed > 0 && o.max_speed <= 1) || o.cognitive < 0 || o.social < 0 ||
        !std::isfinite(o.cognitive + o.social)) return errc::invalid_argument;
    return detail::bounded(domain, objective, o, [&](const point& start, auto& score)
        -> result<solution<point>> {
        detail::search<point> run(o);
        random_stream rng(o.seed);
        std::vector<detail::member> personal;
        auto status = detail::initialize(personal, run, rng, start, score, o.population, o);
        if (!status) return status.error();
        if (run.done()) return run.finish();

        std::vector<point> position, velocity;
        position.reserve(o.population);
        velocity.reserve(o.population);
        for (const auto& p : personal) {
            position.push_back(p.x);
            velocity.emplace_back(start.size());
            for (auto& v : velocity.back()) v = o.max_speed * (2 * rng.unit() - 1);
        }
        point global;
        for (;;) {
            ++run.iterations;
            if (!run.best()) return errc::invalid_data;
            global = *run.best();
            for (std::size_t i = 0; i < o.population; ++i) {
                auto& x = position[i];
                for (std::size_t j = 0; j < x.size(); ++j) {
                    auto& v = velocity[i][j];
                    const auto own = o.cognitive * rng.unit() * (personal[i].x[j] - x[j]);
                    const auto shared = o.social * rng.unit() * (global[j] - x[j]);
                    v = std::clamp(o.inertia * v + own + shared, -o.max_speed, o.max_speed);
                    const auto proposed = x[j] + v;
                    x[j] = detail::fold(proposed);
                    if (proposed != x[j]) v *= -0.5;
                }
                auto value = run.evaluate(x, score);
                if (!value) return value.error();
                if (run.better(*value, personal[i].value)) personal[i] = {x, *value};
                if (run.done()) return run.finish();
            }
        }
    });
}

} // namespace cpx::optimize
