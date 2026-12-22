#pragma once

#include <cpx/optimize_common.hpp>

namespace cpx::optimize {

struct annealing_options : options {
    double initial_temperature = 1;
    double final_temperature = 1e-6;
    double step = 0.25; // Initial radius in the unit box.
};

namespace detail {

inline bool valid_annealing(const annealing_options& o) {
    return valid(o) && std::isfinite(o.initial_temperature) && o.final_temperature > 0 &&
           o.final_temperature <= o.initial_temperature;
}

// Interpolate in log space. The quotient of two finite temperatures
// can underflow even when every scheduled temperature is representable.
inline double temperature(const annealing_options& o, std::size_t trial) {
    if (!trial || o.initial_temperature == o.final_temperature) return o.initial_temperature;
    if (trial == o.max_evaluations - 2) return o.final_temperature;
    const double t = static_cast<double>(trial) / static_cast<double>(o.max_evaluations - 2);
    const double x = std::exp((1 - t) * std::log(o.initial_temperature) +
                              t * std::log(o.final_temperature));
    return (std::max)(o.final_temperature, (std::min)(x, o.initial_temperature));
}

inline double penalty(double a, double b, double temperature) {
    const double delta = std::abs(a - b);
    return std::isfinite(delta) ? delta / temperature : std::abs(a / temperature - b / temperature);
}

struct perturb {
    const annealing_options& opt;
    double scale;

    void operator()(point& x, random_stream& rng, double temperature) const {
        const double radius = opt.step * std::sqrt(temperature / opt.initial_temperature);
        // Coordinate moves can cross individual barriers. Joint moves
        // also follow valleys in which several variables must change.
        if (x.size() == 1 || rng.unit() < 0.5) {
            auto& v = x[rng.index(x.size())];
            v = clamp(v + (2 * rng.unit() - 1) * radius);
        } else {
            for (auto& v : x) v = clamp(v + (2 * rng.unit() - 1) * (scale * radius));
        }
    }
};

} // namespace detail

// Propose changes on a copy. A rejected neighbor must not modify either
// the current state or the best state observed so far.
template<class State, class Objective, class Neighbor>
result<solution<State>> annealing_search(State initial, Objective&& objective, Neighbor&& neighbor,
                                         const annealing_options& o = {}) {
    static_assert(std::is_void_v<std::invoke_result_t<Neighbor&, State&, random_stream&, double>>,
                  "neighbor must update the candidate in place and return void");
    if (!detail::valid_annealing(o)) return errc::invalid_argument;
    detail::search<State> run(o);
    auto value = run.evaluate(initial, objective);
    if (!value) return value.error();
    random_stream rng(o.seed);
    while (!run.done()) {
        const auto t = detail::temperature(o, run.iterations++);
        State candidate = initial;
        std::invoke(neighbor, candidate, rng, t);
        auto v = run.evaluate(candidate, objective);
        if (!v) return v.error();
        if (!run.better(*value, *v) || rng.unit() < std::exp(-detail::penalty(*value, *v, t))) {
            initial = std::move(candidate);
            value = v;
        }
    }
    return run.finish();
}

template<class Objective>
result<solution<point>> simulated_annealing(const box& domain, Objective&& objective,
                                            const annealing_options& o = {}) {
    if (!detail::valid_annealing(o) || !(o.step > 0 && o.step <= 1)) return errc::invalid_argument;
    return detail::bounded(domain, objective, o, [&](const point& start, auto& score) {
        const double scale = 1 / std::sqrt(static_cast<double>(start.size()));
        return annealing_search(start, score, detail::perturb{o, scale}, o);
    });
}

} // namespace cpx::optimize
