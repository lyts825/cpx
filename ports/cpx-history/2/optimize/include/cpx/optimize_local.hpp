#pragma once

#include <cpx/optimize_common.hpp>

namespace cpx::optimize {

struct golden_options : options {
    double tolerance = 1e-10; // Fraction of the initial interval width.
};

// Search a unimodal objective. Score both ends as well, so a monotone
// objective can return the exact boundary. Reuse one inner point per cut.
template<class Objective>
result<solution<double>> golden_section(const bound& interval, Objective&& objective,
                                         const golden_options& o = {}) {
    if (!detail::probability(o.tolerance)) return errc::invalid_argument;
    const box domain{interval};
    detail::unit_box space(domain);
    auto valid = space.initialize(o);
    if (!valid) return valid.error();

    detail::search<double> run(o);
    const double start = space.expand(space.start).front();
    auto first = run.evaluate(start, objective);
    if (!first) return first.error();
    if (run.done() || space.start.empty()) return run.finish();
    for (double x : {interval.lower, interval.upper}) {
        if (x == start) continue;
        auto v = run.evaluate(x, objective);
        if (!v) return v.error();
        if (run.done()) return run.finish();
    }

    constexpr double ratio = 0.6180339887498948482;
    double lo = 0, hi = 1, a = 1 - ratio, b = ratio;
    std::optional<double> left, right;
    while (hi - lo > o.tolerance && lo < a && a < b && b < hi) {
        const double x = detail::interpolate(interval, a);
        const double y = detail::interpolate(interval, b);
        if (x == y) break;
        if (!left) {
            auto v = run.evaluate(x, objective);
            if (!v) return v.error();
            if (run.done()) return run.finish();
            left = *v;
        }
        if (!right) {
            auto v = run.evaluate(y, objective);
            if (!v) return v.error();
            if (run.done()) return run.finish();
            right = *v;
        }
        ++run.iterations;
        if (run.better(*right, *left)) {
            lo = a;
            a = b;
            left = right;
            b = lo + ratio * (hi - lo);
            right.reset();
        } else {
            hi = b;
            b = a;
            right = left;
            a = hi - ratio * (hi - lo);
            left.reset();
        }
    }
    return run.finish();
}

struct pattern_options : options {
    double step = 0.25;
    double shrink = 0.5;
    double tolerance = 1e-9;
};

// Coordinate exploration followed by a pattern step along the last
// displacement. The step shrinks only after a full unsuccessful poll.
template<class Objective>
result<solution<point>> pattern_search(const box& domain, Objective&& objective,
                                        const pattern_options& o = {}) {
    if (!(o.step > 0 && o.step <= 1) || !(o.shrink > 0 && o.shrink < 1) ||
        !(o.tolerance > 0 && o.tolerance <= o.step)) return errc::invalid_argument;
    return detail::bounded(domain, objective, o, [&](const point& start, auto& score)
        -> result<solution<point>> {
        detail::search<point> run(o);
        auto value = run.evaluate(start, score);
        if (!value) return value.error();
        point base = start, trial = start;
        double step = o.step;
        while (!run.done() && step >= o.tolerance) {
            ++run.iterations;
            const auto previous = base;
            bool polled = false;
            for (std::size_t j = 0; j < base.size(); ++j) {
                for (double delta : {step, -step}) {
                    trial[j] = detail::clamp(base[j] + delta);
                    if (trial[j] == base[j]) continue;
                    polled = true;
                    auto v = run.evaluate(trial, score);
                    if (!v) return v.error();
                    if (run.done()) return run.finish();
                    if (run.better(*v, *value)) {
                        base[j] = trial[j];
                        value = v;
                        break;
                    }
                    trial[j] = base[j];
                }
            }
            if (base == previous) {
                // If every trial rounded back to its starting coordinate,
                // no smaller step can produce a different point.
                if (!polled) break;
                const double next = step * o.shrink;
                if (next == step) break;
                step = next;
                continue;
            }
            for (std::size_t i = 0; i < base.size(); ++i)
                trial[i] = detail::clamp(base[i] + (base[i] - previous[i]));
            if (trial == base) continue;
            auto v = run.evaluate(trial, score);
            if (!v) return v.error();
            if (run.better(*v, *value)) {
                base = trial;
                value = v;
            } else {
                trial = base;
            }
        }
        return run.finish();
    });
}

} // namespace cpx::optimize
