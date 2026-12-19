#pragma once

#include <cpx/optimize_common.hpp>

namespace cpx::optimize {

struct simplex_options : options {
    double step = 0.1;
    double tolerance = 1e-9;       // Coordinate spread relative to box width.
    double value_tolerance = 1e-12; // Absolute spread of objective values.
};

namespace detail {

inline void rank_simplex(std::vector<member>& simplex, const search<point>& run) {
    std::sort(simplex.begin(), simplex.end(), [&](const member& a, const member& b) {
        return a.value == b.value ? a.x < b.x : run.better(a.value, b.value);
    });
}

inline bool compact(const std::vector<member>& simplex, const simplex_options& o) {
    const auto& best = simplex.front();
    for (std::size_t i = 1; i < simplex.size(); ++i) {
        const auto& p = simplex[i];
        if (std::abs(p.value - best.value) > o.value_tolerance) return false;
        for (std::size_t j = 0; j < p.x.size(); ++j)
            if (std::abs(p.x[j] - best.x[j]) > o.tolerance) return false;
    }
    return true;
}

} // namespace detail

template<class Objective>
result<solution<point>> nelder_mead(const box& domain, Objective&& objective,
                                    const simplex_options& o = {}) {
    if (!(o.step > 0 && o.step <= 1) || !std::isfinite(o.tolerance) || o.tolerance < 0 ||
        !std::isfinite(o.value_tolerance) || o.value_tolerance < 0) return errc::invalid_argument;
    return detail::bounded(domain, objective, o, [&](const point& start, auto& score)
        -> result<solution<point>> {
        const auto n = start.size();
        std::vector<detail::member> simplex;
        if (!detail::fits(n + 1, n, o) || n >= simplex.max_size()) return errc::too_large;
        detail::search<point> run(o);
        simplex.reserve((std::min)(n + 1, o.max_evaluations));
        for (std::size_t i = 0; i <= n; ++i) {
            auto x = start;
            if (i) {
                auto& u = x[i - 1];
                u = detail::clamp(u <= 0.5 ? u + o.step : u - o.step);
            }
            auto v = run.evaluate(x, score);
            if (!v) return v.error();
            if (run.done()) return run.finish();
            simplex.push_back({std::move(x), *v});
        }

        point center(n);
        for (;;) {
            detail::rank_simplex(simplex, run);
            if (detail::compact(simplex, o)) return run.finish();
            ++run.iterations;
            const auto& best = simplex.front();
            auto& worst = simplex.back();
            std::fill(center.begin(), center.end(), 0.0);
            for (std::size_t i = 0; i < n; ++i)
                for (std::size_t j = 0; j < n; ++j) center[j] += simplex[i].x[j];
            for (auto& x : center) x /= static_cast<double>(n);

            auto trial = [&](double factor) -> result<detail::member> {
                point x(n);
                for (std::size_t j = 0; j < n; ++j)
                    x[j] = detail::fold(center[j] + factor * (center[j] - worst.x[j]));
                auto value = run.evaluate(x, score);
                if (!value) return value.error();
                return detail::member{std::move(x), *value};
            };
            auto reflected = trial(1.0);
            if (!reflected) return reflected.error();
            if (run.done()) return run.finish();

            if (run.better(reflected->value, best.value)) {
                auto expanded = trial(2.0);
                if (!expanded) return expanded.error();
                if (run.done()) return run.finish();
                worst = run.better(expanded->value, reflected->value)
                      ? std::move(*expanded) : std::move(*reflected);
                continue;
            }
            if (run.better(reflected->value, simplex[n - 1].value)) {
                worst = std::move(*reflected);
                continue;
            }

            const bool outside = run.better(reflected->value, worst.value);
            auto contracted = trial(outside ? 0.5 : -0.5);
            if (!contracted) return contracted.error();
            if (run.done()) return run.finish();
            if (outside ? !run.better(reflected->value, contracted->value)
                        : run.better(contracted->value, worst.value)) {
                worst = std::move(*contracted);
                continue;
            }

            // Failed contraction. Shrink all vertices except the best.
            for (std::size_t i = 1; i <= n; ++i) {
                auto& p = simplex[i];
                for (std::size_t j = 0; j < n; ++j) p.x[j] = 0.5 * (p.x[j] + best.x[j]);
                auto v = run.evaluate(p.x, score);
                if (!v) return v.error();
                if (run.done()) return run.finish();
                p.value = *v;
            }
        }
    });
}

} // namespace cpx::optimize
