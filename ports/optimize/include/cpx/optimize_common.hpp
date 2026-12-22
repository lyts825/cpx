#pragma once

#include <cpx/result.hpp>
#include <algorithm>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <optional>
#include <random>
#include <type_traits>
#include <utility>
#include <vector>

namespace cpx::optimize {

using point = std::vector<double>;
using permutation = std::vector<std::size_t>;
using binary = std::vector<bool>;

struct bound {
    double lower, upper;
    std::optional<double> initial = std::nullopt;
};
using box = std::vector<bound>;

enum class goal { minimize, maximize };
enum class stop_reason { budget, target, stalled, converged };

struct options {
    goal direction = goal::minimize;
    std::uint64_t seed = 0;
    std::size_t max_evaluations = 10'000;
    std::size_t stall_evaluations = 0; // Zero disables the stall check.
    std::optional<double> target;
    std::size_t max_cells = 1'000'000; // Per dense table, not a byte limit.
};

template<class State>
struct solution {
    State best;
    double value;
    double initial_value; // Score of the first candidate.
    std::size_t evaluations;
    std::size_t best_evaluation; // One-based, first occurrence of the best score.
    std::size_t iterations;      // Rounds started, excluding initialization.
    stop_reason reason;
};

// Specify the conversion from mt19937_64 to avoid implementation-dependent
// distribution algorithms. Each solver owns a fresh stream.
class random_stream {
    std::mt19937_64 engine_;

public:
    explicit random_stream(std::uint64_t seed) : engine_(seed) {}
    double unit() { return static_cast<double>(engine_() >> 11) * 0x1p-53; }
    std::size_t index(std::size_t count) {
        if (count < 2) return 0;
        const auto n = static_cast<std::uint64_t>(count);
        const auto skip = (std::uint64_t{0} - n) % n;
        auto x = engine_();
        while (x < skip) x = engine_();
        return static_cast<std::size_t>(x % n);
    }
};

namespace detail {

inline bool valid(const options& o) {
    return (o.direction == goal::minimize || o.direction == goal::maximize) &&
           o.max_evaluations && (!o.target || std::isfinite(*o.target));
}

inline bool probability(double x) { return x >= 0 && x <= 1; }
inline double clamp(double x) { return (std::max)(0.0, (std::min)(1.0, x)); }

// Reflect a trial in [-2, 3] into the unit interval. Projection alone
// can collapse a population or simplex onto a face of the box.
inline double fold(double x) {
    x = std::abs(x);
    if (x > 2) x -= 2;
    return x <= 1 ? x : 2 - x;
}

inline bool fits(std::size_t rows, std::size_t columns, const options& o) {
    return rows && columns && rows <= o.max_cells / columns &&
           rows <= std::vector<point>{}.max_size() && columns <= point{}.max_size();
}

template<class T>
result<double> score(T value) {
    static_assert(std::is_arithmetic_v<T>, "An objective must return a number or cpx::result<number>");
    const double x = static_cast<double>(value);
    if (!std::isfinite(x)) return errc::invalid_data;
    return x;
}

template<class T>
result<double> score(const result<T>& value) {
    if (!value) return value.error();
    return score(*value);
}

// Record every evaluated candidate, even a reflection awaiting expansion
// or a partial generation that cannot be committed before the budget ends.
template<class State>
class search {
    options opt_;
    std::optional<State> best_;
    double value_ = 0, first_ = 0;
    std::size_t calls_ = 0, improved_ = 0;
public:
    std::size_t iterations = 0;

    explicit search(const options& o) : opt_(o) {}
    bool better(double a, double b) const {
        return opt_.direction == goal::minimize ? a < b : a > b;
    }
    double best_value() const { return value_; }
    const std::optional<State>& best() const { return best_; }

    template<class Objective>
    result<double> evaluate(const State& state, Objective& objective) {
        auto v = score(std::invoke(objective, state));
        if (!v) return v.error();
        if (!calls_) first_ = *v;
        ++calls_;
        if (!best_ || better(*v, value_)) {
            // 连续优化常会在连续多步刷新最优值，沿用等长向量的存储空间。
            // 自定义状态仍只要求可复制构造，不额外要求可赋值。
            if constexpr (std::is_same_v<State, point>) best_ = state;
            else best_.emplace(state);
            value_ = *v;
            improved_ = calls_;
        }
        return v;
    }
    std::optional<stop_reason> stop() const {
        if (opt_.target && !better(*opt_.target, value_)) return stop_reason::target;
        if (calls_ >= opt_.max_evaluations) return stop_reason::budget;
        if (opt_.stall_evaluations && calls_ - improved_ >= opt_.stall_evaluations)
            return stop_reason::stalled;
        return std::nullopt;
    }
    bool done() const { return stop().has_value(); }
    solution<State> finish(stop_reason fallback = stop_reason::converged) {
        return {std::move(*best_), value_, first_, calls_, improved_, iterations,
                stop().value_or(fallback)};
    }
};

struct member {
    point x;
    double value;
};

inline point random_point(std::size_t n, random_stream& rng) {
    point x(n);
    for (double& v : x) v = rng.unit();
    return x;
}

// Algorithms operate on the free coordinates of a unit box. Normalize
// without subtracting opposite extremes when the full span overflows.
inline double normalized(const bound& b) {
    if (!b.initial) return 0.5;
    const double width = b.upper - b.lower;
    if (std::isfinite(width)) return clamp((*b.initial - b.lower) / width);
    return clamp((*b.initial * 0.5 - b.lower * 0.5) / (b.upper * 0.5 - b.lower * 0.5));
}

inline double interpolate(const bound& b, double u) {
    if (u <= 0) return b.lower;
    if (u >= 1) return b.upper;
    const double x = b.lower < 0 && b.upper > 0
        ? (1 - u) * b.lower + u * b.upper
        : b.lower + u * (b.upper - b.lower);
    return (std::max)(b.lower, (std::min)(b.upper, x));
}

// 有界无导数算法与梯度算法共用区间校验。上下限相等表示固定坐标。
inline bool valid_bound(const bound& b) {
    return std::isfinite(b.lower) && std::isfinite(b.upper) && b.lower <= b.upper &&
           (!b.initial || (std::isfinite(*b.initial) && *b.initial >= b.lower && *b.initial <= b.upper));
}

// Keep the coordinate transform independent of each solver and objective.
// Reuse one full-size point for the duration of a synchronous search.
class unit_box {
    const box& domain_;
    std::vector<std::size_t> free_;
public:
    point start, x;

    explicit unit_box(const box& domain) : domain_(domain) {}

    result<void> initialize(const options& o) {
        if (!valid(o) || domain_.empty()) return errc::invalid_argument;
        if (!fits(1, domain_.size(), o)) return errc::too_large;
        for (const auto& b : domain_) {
            if (!valid_bound(b)) return errc::invalid_argument;
            if (b.lower < b.upper) {
                free_.push_back(x.size());
                start.push_back(normalized(b));
            }
            x.push_back(b.lower);
        }
        return {};
    }

    const point& expand(const point& u) {
        for (std::size_t j = 0; j < free_.size(); ++j) {
            const auto i = free_[j];
            const auto& b = domain_[i];
            x[i] = b.initial && u[j] == start[j] ? *b.initial : interpolate(b, u[j]);
        }
        return x;
    }
};

template<class Objective>
struct mapped_score {
    unit_box& space;
    Objective& objective;

    decltype(auto) operator()(const point& u) const {
        return std::invoke(objective, space.expand(u));
    }
};

template<class Objective, class Solver>
result<solution<point>> bounded(const box& domain, Objective& objective,
                                const options& o, Solver solver) {
    unit_box space(domain);
    auto status = space.initialize(o);
    if (!status) return status.error();
    if (space.start.empty()) {
        search<point> run(o);
        auto v = run.evaluate(space.x, objective);
        if (!v) return v.error();
        return run.finish();
    }
    mapped_score<Objective> mapped{space, objective};
    auto answer = solver(std::as_const(space.start), mapped);
    if (!answer) return answer.error();
    space.expand(answer->best);
    answer->best = std::move(space.x);
    return answer;
}

} // namespace detail
} // namespace cpx::optimize
