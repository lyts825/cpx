#pragma once

#include <cpx/optimize_genetic.hpp>
#include <cpx/optimize_population.hpp>

namespace cpx::optimize {

struct bee_options : options {
    std::size_t population = 32; // Food sources; as many onlookers as sources.
    std::size_t abandon_after = 40;
};

struct entropy_options : options {
    std::size_t population = 64;
    std::size_t elite = 8;
    double smoothing = 0.75; // Weight assigned to the new estimate.
    double initial_spread = 0.25; // Standard deviation in the unit box.
    double spread_floor = 1e-8;
    double probability_floor = 0.02; // Binary sampling only.
};

namespace detail {

// The polar transformation produces two independent standard normal draws.
class normal_source {
    double spare_ = 0;
    bool ready_ = false;
public:
    double operator()(random_stream& rng) {
        if (ready_) {
            ready_ = false;
            return spare_;
        }
        double a, b, r;
        do {
            a = 2 * rng.unit() - 1;
            b = 2 * rng.unit() - 1;
            r = a * a + b * b;
        } while (r == 0 || r >= 1);
        const double scale = std::sqrt(-2 * std::log(r) / r);
        spare_ = scale * b;
        ready_ = true;
        return scale * a;
    }
};

inline bool valid_entropy(const entropy_options& o) {
    return valid(o) && o.population >= 2 && o.elite > 0 && o.elite < o.population &&
           o.smoothing > 0 && o.smoothing <= 1;
}

struct normal_model {
    point mean, spread;
    normal_source normal;

    point sample(random_stream& rng) {
        point x(mean.size());
        for (std::size_t j = 0; j < x.size(); ++j)
            x[j] = clamp(mean[j] + spread[j] * normal(rng));
        return x;
    }

    void update(const std::vector<individual<point>>& group, const permutation& order,
                const entropy_options& o) {
        for (std::size_t j = 0; j < mean.size(); ++j) {
            double center = 0, sum = 0;
            for (std::size_t i = 0; i < o.elite; ++i) {
                const double x = group[order[i]].genes[j];
                const double delta = x - center;
                center += delta / (i + 1);
                sum += delta * (x - center);
            }
            const auto sigma = std::sqrt((std::max)(0.0, sum) / o.elite);
            mean[j] += o.smoothing * (center - mean[j]);
            spread[j] = (std::max)(o.spread_floor, spread[j] + o.smoothing * (sigma - spread[j]));
        }
    }
};

struct binary_model {
    point probability;

    binary sample(random_stream& rng) const {
        binary x(probability.size());
        for (std::size_t j = 0; j < x.size(); ++j) x[j] = rng.unit() < probability[j];
        return x;
    }

    void update(const std::vector<individual<binary>>& group, const permutation& order,
                const entropy_options& o) {
        for (std::size_t j = 0; j < probability.size(); ++j) {
            double frequency = 0;
            for (std::size_t i = 0; i < o.elite; ++i)
                if (group[order[i]].genes[j]) ++frequency;
            auto& p = probability[j];
            p = std::clamp(p + o.smoothing * (frequency / o.elite - p),
                           o.probability_floor, 1 - o.probability_floor);
        }
    }
};

template<class State, class Objective, class Model>
result<solution<State>> estimate_distribution(const State& initial, Objective& objective,
                                               Model model, const entropy_options& o) {
    std::vector<individual<State>> group;
    if (o.population > group.max_size() || o.population > permutation{}.max_size()) return errc::too_large;
    search<State> run(o);
    random_stream rng(o.seed);
    permutation order;
    group.reserve((std::min)(o.population, o.max_evaluations));
    for (;;) {
        group.clear();
        for (std::size_t i = 0; i < o.population; ++i) {
            auto x = !run.iterations && !i ? initial : model.sample(rng);
            auto v = run.evaluate(x, objective);
            if (!v) return v.error();
            if (run.done()) return run.finish();
            group.push_back({std::move(x), *v});
        }
        order.resize(o.population);
        rank_elite(order, o.elite, group, run);
        model.update(group, order, o);
        ++run.iterations;
    }
}

} // namespace detail

// Employed bees visit each source. Onlookers select by two-way tournament,
// so negative, zero and very large scores need no fitness transformation.
template<class Objective>
result<solution<point>> artificial_bee_colony(const box& domain, Objective&& objective,
                                              const bee_options& o = {}) {
    if (o.population < 2 || !o.abandon_after) return errc::invalid_argument;
    return detail::bounded(domain, objective, o, [&](const point& start, auto& score)
        -> result<solution<point>> {
        detail::search<point> run(o);
        random_stream rng(o.seed);
        std::vector<detail::member> sources;
        auto status = detail::initialize(sources, run, rng, start, score, o.population, o);
        if (!status) return status.error();
        if (run.done()) return run.finish();
        permutation failures(sources.size());
        auto partner = [&](std::size_t i) {
            const auto k = rng.index(sources.size() - 1);
            return k >= i ? k + 1 : k;
        };
        for (;;) {
            ++run.iterations;
            for (bool onlooker : {false, true}) {
                for (std::size_t k = 0; k < sources.size(); ++k) {
                    auto i = k;
                    if (onlooker) {
                        i = rng.index(sources.size());
                        const auto challenger = partner(i);
                        if (run.better(sources[challenger].value, sources[i].value)) i = challenger;
                    }
                    auto trial = sources[i].x;
                    const auto j = rng.index(trial.size());
                    const auto delta = trial[j] - sources[partner(i)].x[j];
                    trial[j] = detail::clamp(trial[j] + (2 * rng.unit() - 1) * delta);
                    auto v = run.evaluate(trial, score);
                    if (!v) return v.error();
                    if (run.done()) return run.finish();
                    if (run.better(*v, sources[i].value)) {
                        sources[i] = {std::move(trial), *v};
                        failures[i] = 0;
                    } else {
                        ++failures[i];
                    }
                }
            }
            // A scout replaces the most stagnant source. The global best survives.
            const auto stale = std::max_element(failures.begin(), failures.end());
            if (*stale >= o.abandon_after) {
                const auto i = static_cast<std::size_t>(stale - failures.begin());
                auto x = detail::random_point(start.size(), rng);
                auto v = run.evaluate(x, score);
                if (!v) return v.error();
                if (run.done()) return run.finish();
                sources[i] = {std::move(x), *v};
                failures[i] = 0;
            }
        }
    });
}

template<class Objective>
result<solution<point>> cross_entropy(const box& domain, Objective&& objective,
                                       const entropy_options& o = {}) {
    if (!detail::valid_entropy(o) || !(o.initial_spread > 0 && o.initial_spread <= 1) ||
        !(o.spread_floor >= 0 && o.spread_floor <= o.initial_spread)) return errc::invalid_argument;
    return detail::bounded(domain, objective, o, [&](const point& start, auto& score)
        -> result<solution<point>> {
        if (!detail::fits(o.population, start.size(), o)) return errc::too_large;
        detail::normal_model model{start, point(start.size(), o.initial_spread), {}};
        return detail::estimate_distribution(start, score, std::move(model), o);
    });
}

template<class Objective>
result<solution<binary>> binary_cross_entropy(std::size_t length, Objective&& objective,
                                               const entropy_options& o = {}) {
    if (!length || !detail::valid_entropy(o) ||
        !(o.probability_floor >= 0 && o.probability_floor <= 0.5)) return errc::invalid_argument;
    if (!detail::fits(o.population, length, o)) return errc::too_large;
    return detail::estimate_distribution(binary(length), objective,
                                         detail::binary_model{point(length, 0.5)}, o);
}

} // namespace cpx::optimize
