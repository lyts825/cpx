#pragma once

#include <cpx/optimize_common.hpp>

namespace cpx::optimize {

// Derivatives are with respect to the original coordinates and the original
// objective, even for maximization. A joint callback costs one evaluation.
struct value_gradient {
    double value;
    point gradient;
};

struct gradient_options : options {
    double step = 1;
    double shrink = 0.5;
    double armijo = 1e-4;
    std::size_t max_backtracks = 40;
    double tolerance = 1e-8; // Infinity norm of the projected gradient.
};

struct adam_options : options {
    double learning_rate = 0.01;
    double beta1 = 0.9;
    double beta2 = 0.999;
    double epsilon = 1e-8;
    double tolerance = 1e-8;
};

namespace detail {

inline result<point> gradient_start(const box& domain, const options& o) {
    unit_box space(domain);
    auto status = space.initialize(o);
    if (!status) return status.error();
    space.expand(space.start);
    return std::move(space.x);
}

template<class Objective>
result<value_gradient> differentiate(const point& x, Objective& objective, const box& domain,
                                      const options& o, search<point>& run) {
    result<value_gradient> sample = std::invoke(objective, x);
    if (!sample) return sample.error();
    if (sample->gradient.size() != x.size()) return errc::invalid_data;
    for (std::size_t i = 0; i < x.size(); ++i) {
        auto& g = sample->gradient[i];
        if (!std::isfinite(g)) return errc::invalid_data;
        if (o.direction == goal::maximize) g = -g;
        if ((x[i] == domain[i].lower && g > 0) || (x[i] == domain[i].upper && g < 0))
            g = 0;
    }
    auto score_only = [&](const point&) { return sample->value; };
    auto v = run.evaluate(x, score_only);
    if (!v) return v.error();
    return sample;
}

inline bool stationary(const point& gradient, double tolerance) {
    for (double v : gradient)
        if (std::abs(v) > tolerance) return false;
    return true;
}

inline double project(const bound& b, double x, double step, double direction) {
    return std::clamp(std::fma(-step, direction, x), b.lower, b.upper);
}

} // namespace detail

// Backtrack using the displacement after projection. Count every trial,
// including the ones rejected by the sufficient-decrease condition.
template<class Objective>
result<solution<point>> projected_gradient(const box& domain, Objective&& objective,
                                            const gradient_options& o = {}) {
    if (!(o.step > 0 && std::isfinite(o.step)) || !(o.shrink > 0 && o.shrink < 1) ||
        !(o.armijo > 0 && o.armijo < 1) || !std::isfinite(o.tolerance) || o.tolerance < 0)
        return errc::invalid_argument;
    auto start = detail::gradient_start(domain, o);
    if (!start) return start.error();
    point x = std::move(*start), next(x.size());
    detail::search<point> run(o);
    auto sample = detail::differentiate(x, objective, domain, o, run);
    if (!sample) return sample.error();
    double step = o.step;
    while (!run.done() && !detail::stationary(sample->gradient, o.tolerance)) {
        ++run.iterations;
        for (std::size_t backtracks = 0;; ++backtracks) {
            double required = 0;
            for (std::size_t i = 0; i < x.size(); ++i) {
                const auto g = sample->gradient[i];
                next[i] = detail::project(domain[i], x[i], step, g);
                required += (o.armijo * g) * (x[i] - next[i]);
            }
            if (next == x) return run.finish(stop_reason::stalled);
            auto trial = detail::differentiate(next, objective, domain, o, run);
            if (!trial) return trial.error();
            if (run.done()) return run.finish();
            const double change = o.direction == goal::minimize
                ? sample->value - trial->value : trial->value - sample->value;
            if (change > 0 && change >= required && std::isfinite(required)) {
                x.swap(next);
                sample = std::move(trial);
                step = (std::min)(o.step, step / o.shrink);
                break;
            }
            if (backtracks == o.max_backtracks) return run.finish(stop_reason::stalled);
            step *= o.shrink;
        }
    }
    return run.finish();
}

// Bias-corrected Adam with box projection. Store the square root of the
// second moment, so a finite gradient can be much larger than sqrt(DBL_MAX).
template<class Objective>
result<solution<point>> adam(const box& domain, Objective&& objective, const adam_options& o = {}) {
    if (!(o.learning_rate > 0 && std::isfinite(o.learning_rate)) ||
        !(o.beta1 >= 0 && o.beta1 < 1) || !(o.beta2 >= 0 && o.beta2 < 1) ||
        !(o.epsilon > 0 && std::isfinite(o.epsilon)) || !std::isfinite(o.tolerance) || o.tolerance < 0)
        return errc::invalid_argument;
    auto start = detail::gradient_start(domain, o);
    if (!start) return start.error();
    point x = std::move(*start), first(x.size()), rms(x.size());
    const double old_weight = std::sqrt(o.beta2), new_weight = std::sqrt(1 - o.beta2);
    double correction1 = 0, correction2 = 0;
    detail::search<point> run(o);
    for (;;) {
        auto sample = detail::differentiate(x, objective, domain, o, run);
        if (!sample) return sample.error();
        if (run.done() || detail::stationary(sample->gradient, o.tolerance)) return run.finish();
        ++run.iterations;
        correction1 += (1 - o.beta1) * (1 - correction1);
        correction2 += (1 - o.beta2) * (1 - correction2);
        const double root = std::sqrt(correction2);
        for (std::size_t i = 0; i < x.size(); ++i) {
            const double g = sample->gradient[i];
            first[i] = o.beta1 * first[i] + (1 - o.beta1) * g;
            rms[i] = std::hypot(old_weight * rms[i], new_weight * g);
            if (!std::isfinite(first[i]) || !std::isfinite(rms[i])) return errc::too_large;
            const double denom = rms[i] + o.epsilon * root;
            if (!std::isfinite(denom) || denom == 0) return errc::too_large;
            const double direction = first[i] / denom * (root / correction1);
            if (!std::isfinite(direction)) return errc::too_large;
            x[i] = detail::project(domain[i], x[i], o.learning_rate, direction);
            if ((x[i] == domain[i].lower && direction > 0) ||
                (x[i] == domain[i].upper && direction < 0)) first[i] = 0;
        }
    }
}

} // namespace cpx::optimize
