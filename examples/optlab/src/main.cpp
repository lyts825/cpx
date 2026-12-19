// optlab 演示任务分配、路线排序、参数拟合、选址和多目标取舍。
#include <cpx/optimize.hpp>
#include <cpx/process_args.hpp>
#include <algorithm>
#include <cerrno>
#include <charconv>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <cstdlib>
#include <iomanip>
#include <iostream>
#include <numeric>
#include <string>
#include <string_view>
#include <system_error>
#include <utility>
#include <vector>

namespace {

namespace opt = cpx::optimize;
using cpx::errc;
using cpx::result;
using arguments = std::vector<std::string>;

constexpr auto usage =
    "Usage: optlab [--seed N] [--budget N] [--stats] COMMAND\n"
    "  balance ga|sa|tabu|ce DURATION ...\n"
    "  route ants|ga|sa|tabu|2opt [--polish] [--] X:Y X:Y ...\n"
    "  fit ga|sa|de|pso|nm|bees|ce|cma|pattern|gd|adam LIMIT [--polish] [--] X:Y X:Y ...\n"
    "  axis golden [--] X:Y X:Y ...\n"
    "  trade nsga2 COST:GAIN ...\n";

template<class T>
bool integer(std::string_view s, T& value) {
    if (s.empty()) return false;
    const auto end = s.data() + s.size();
    const auto parsed = std::from_chars(s.data(), end, value);
    return parsed.ec == std::errc{} && parsed.ptr == end;
}

bool number(const std::string& s, double& out) {
    if (s.empty() || s.find_first_not_of("0123456789+-.eE") != s.npos) return false;
    char* end = nullptr;
    errno = 0;
    out = std::strtod(s.c_str(), &end);
    return end == s.c_str() + s.size() && errno != ERANGE && std::isfinite(out);
}

using samples = std::vector<std::pair<double, double>>;

result<samples> parse_pairs(const arguments& args, std::size_t first, std::size_t limit) {
    if (args.size() < first + 2) return errc::invalid_argument;
    if (args.size() - first > limit) return errc::too_large;
    samples values;
    for (auto i = first; i < args.size(); ++i) {
        const auto& s = args[i];
        const auto sep = s.find(':');
        double x, y;
        if (sep == s.npos || !number(s.substr(0, sep), x) || !number(s.substr(sep + 1), y))
            return errc::invalid_argument;
        values.emplace_back(x, y);
    }
    return values;
}

struct settings {
    std::uint64_t seed = 0;
    std::size_t budget = 10'000;
    bool stats = false, polish = false;

    template<class T>
    T configure() const {
        T options;
        options.seed = seed;
        options.max_evaluations = budget;
        return options;
    }

    template<class State>
    void report(const opt::solution<State>& answer) const {
        if (!stats) return;
        const char* reason = "converged";
        if (answer.reason == opt::stop_reason::target) reason = "target";
        if (answer.reason == opt::stop_reason::budget) reason = "budget";
        if (answer.reason == opt::stop_reason::stalled) reason = "stalled";
        std::cout << "seed=" << seed << " evaluations=" << answer.evaluations
                  << " best_at=" << answer.best_evaluation << " stop=" << reason << '\n';
    }

    std::size_t reserve() const {
        return polish ? (std::min)(budget / 5, std::size_t{500}) : 0;
    }
};

// 两段搜索共用总预算。第二段的起点评估也计入总数。
template<class State>
void combine(opt::solution<State>& first, opt::solution<State>&& second) {
    if (second.value < first.value) {
        first.best = std::move(second.best);
        first.value = second.value;
        first.best_evaluation = first.evaluations + second.best_evaluation;
    }
    first.evaluations += second.evaluations;
    first.iterations += second.iterations;
    first.reason = second.reason;
}

double display(double x) { return std::abs(x) < 0.00005 ? 0.0 : x; }

// 每一位表示一项任务交给哪台机器。总时长为奇数时，最小负载差至少为 1。
result<void> balance(const arguments& args, const settings& cfg) {
    if (args.size() < 3 || cfg.polish) return errc::invalid_argument;
    if (args.size() - 2 > 256) return errc::too_large;
    std::vector<std::uint32_t> jobs(args.size() - 2);
    std::int64_t total = 0;
    for (std::size_t i = 0; i < jobs.size(); ++i) {
        if (!integer(args[i + 2], jobs[i]) || !jobs[i]) return errc::invalid_argument;
        total += jobs[i];
    }
    auto gap = [&](const opt::binary& assigned) {
        std::int64_t difference = total;
        for (std::size_t i = 0; i < jobs.size(); ++i)
            if (assigned[i]) difference -= 2LL * jobs[i];
        return std::abs(difference);
    };
    auto solve = [&]() -> result<opt::solution<opt::binary>> {
        if (args[1] == "ga") {
            auto o = cfg.configure<opt::genetic_options>();
            o.target = total % 2;
            return opt::binary_genetic(jobs.size(), gap, o);
        }
        if (args[1] == "sa") {
            auto o = cfg.configure<opt::annealing_options>();
            o.target = total % 2;
            o.initial_temperature = static_cast<double>(total) / jobs.size();
            auto move = [](opt::binary& x, opt::random_stream& rng, double) {
                x[rng.index(x.size())].flip();
            };
            return opt::annealing_search(opt::binary(jobs.size()), gap, move, o);
        }
        if (args[1] == "tabu") {
            auto o = cfg.configure<opt::tabu_options>();
            o.target = total % 2;
            return opt::binary_tabu(opt::binary(jobs.size()), gap, o);
        }
        if (args[1] == "ce") {
            auto o = cfg.configure<opt::entropy_options>();
            o.target = total % 2;
            return opt::binary_cross_entropy(jobs.size(), gap, o);
        }
        return errc::invalid_argument;
    };
    auto r = solve();
    if (!r) return r.error();
    // 固定把任务 0 所在的一组放在前面。
    std::int64_t first = 0;
    for (std::size_t i = 0; i < jobs.size(); ++i)
        if (r->best[i] == r->best[0]) first += jobs[i];
    std::cout << "loads=" << first << ',' << total - first << " first";
    for (std::size_t i = 0; i < jobs.size(); ++i)
        if (r->best[i] == r->best[0]) std::cout << ' ' << i;
    std::cout << '\n';
    cfg.report(*r);
    return {};
}

result<void> route(const arguments& args, const settings& cfg) {
    if (args.size() < 2 || (cfg.polish && (cfg.budget < 5 || args[1] == "2opt")))
        return errc::invalid_argument;
    auto cities = parse_pairs(args, 2, 64);
    if (!cities) return cities.error();
    const auto n = cities->size();
    opt::cost_matrix costs(n, opt::point(n));
    double scale = 0;
    for (std::size_t i = 0; i < n; ++i) {
        for (std::size_t j = 0; j < i; ++j) {
            const double d = std::hypot((*cities)[i].first - (*cities)[j].first,
                                        (*cities)[i].second - (*cities)[j].second);
            if (!std::isfinite(d)) return errc::too_large;
            costs[i][j] = costs[j][i] = d;
            scale = (std::max)(scale, d);
        }
    }
    auto length = [&](const opt::permutation& x) { return opt::tour_cost(costs, x); };
    settings primary = cfg;
    primary.budget -= cfg.reserve();
    auto solve = [&]() -> result<opt::solution<opt::permutation>> {
        if (args[1] == "ants") return opt::ant_colony(costs, primary.configure<opt::ant_options>());
        if (args[1] == "ga")
            return opt::permutation_genetic(n, length, primary.configure<opt::genetic_options>());
        if (args[1] == "2opt") return opt::two_opt(costs, {}, primary.configure<opt::options>());
        opt::permutation path(n);
        std::iota(path.begin(), path.end(), std::size_t{0});
        if (args[1] == "tabu")
            return opt::permutation_tabu(std::move(path), length, primary.configure<opt::tabu_options>());
        if (args[1] == "sa") {
            auto reverse = [](opt::permutation& x, opt::random_stream& rng, double) {
                auto i = rng.index(x.size()), j = rng.index(x.size() - 1);
                if (j >= i) ++j;
                if (j < i) std::swap(i, j);
                std::reverse(x.begin() + i, x.begin() + j + 1);
            };
            auto o = primary.configure<opt::annealing_options>();
            o.initial_temperature = (std::max)(1e-6, scale);
            return opt::annealing_search(std::move(path), length, reverse, o);
        }
        return errc::invalid_argument;
    };
    auto r = solve();
    if (!r) return r.error();
    if (cfg.polish) {
        opt::options local;
        local.max_evaluations = cfg.reserve();
        auto refined = opt::two_opt(costs, r->best, local);
        if (!refined) return refined.error();
        combine(*r, std::move(*refined));
    }
    // 欧氏距离对称，同一条环路按从 0 出发、第二个编号较小的方向输出。
    auto& path = r->best;
    std::rotate(path.begin(), std::find(path.begin(), path.end(), 0), path.end());
    if (path[1] > path.back()) std::reverse(path.begin() + 1, path.end());
    std::cout << std::fixed << std::setprecision(4) << "length=" << r->value << " route";
    for (auto i : path) std::cout << ' ' << i;
    std::cout << " 0\n";
    cfg.report(*r);
    return {};
}

// 用均方误差拟合 y = ax + b。可从总预算中留出一部分，用单纯形法继续搜索。
result<void> fit(const arguments& args, const settings& cfg) {
    double limit;
    if (args.size() < 3 || !number(args[2], limit) || limit <= 0) return errc::invalid_argument;
    if (cfg.polish && (args[1] == "nm" || cfg.budget < 5)) return errc::invalid_argument;
    auto data = parse_pairs(args, 3, 256);
    if (!data) return data.error();
    opt::box domain{{-limit, limit}, {-limit, limit}};
    auto loss = [&](const opt::point& p, opt::point* gradient) -> result<double> {
        double sum = 0;
        for (auto [x, y] : *data) {
            const double delta = p[0] * x + p[1] - y;
            sum += delta * delta;
            if (gradient) {
                (*gradient)[0] += delta * x;
                (*gradient)[1] += delta;
            }
        }
        if (!std::isfinite(sum)) return errc::too_large;
        if (gradient) {
            for (auto& g : *gradient) {
                g *= 2.0 / data->size();
                if (!std::isfinite(g)) return errc::too_large;
            }
        }
        return sum / data->size();
    };
    auto error = [&](const opt::point& p) { return loss(p, nullptr); };
    auto derivative = [&](const opt::point& p) -> result<opt::value_gradient> {
        opt::point gradient(2);
        auto value = loss(p, &gradient);
        if (!value) return value.error();
        return opt::value_gradient{*value, std::move(gradient)};
    };
    settings primary = cfg;
    primary.budget -= cfg.reserve();
    auto solve = [&]() -> result<opt::solution<opt::point>> {
        if (args[1] == "ga") return opt::genetic(domain, error, primary.configure<opt::genetic_options>());
        if (args[1] == "sa")
            return opt::simulated_annealing(domain, error, primary.configure<opt::annealing_options>());
        if (args[1] == "de")
            return opt::differential_evolution(domain, error, primary.configure<opt::differential_options>());
        if (args[1] == "pso") return opt::particle_swarm(domain, error, primary.configure<opt::swarm_options>());
        if (args[1] == "nm") return opt::nelder_mead(domain, error, primary.configure<opt::simplex_options>());
        if (args[1] == "bees")
            return opt::artificial_bee_colony(domain, error, primary.configure<opt::bee_options>());
        if (args[1] == "ce") return opt::cross_entropy(domain, error, primary.configure<opt::entropy_options>());
        if (args[1] == "cma") return opt::cma_es(domain, error, primary.configure<opt::cma_options>());
        if (args[1] == "pattern")
            return opt::pattern_search(domain, error, primary.configure<opt::pattern_options>());
        if (args[1] == "gd")
            return opt::projected_gradient(domain, derivative, primary.configure<opt::gradient_options>());
        if (args[1] == "adam") return opt::adam(domain, derivative, primary.configure<opt::adam_options>());
        return errc::invalid_argument;
    };
    auto r = solve();
    if (!r) return r.error();
    if (cfg.polish) {
        for (std::size_t i = 0; i < domain.size(); ++i) domain[i].initial = r->best[i];
        opt::simplex_options local;
        local.max_evaluations = cfg.reserve();
        auto refined = opt::nelder_mead(domain, error, local);
        if (!refined) return refined.error();
        combine(*r, std::move(*refined));
    }
    std::cout << std::fixed << std::setprecision(4)
              << "slope=" << display(r->best[0]) << " intercept=" << display(r->best[1])
              << " mse=" << r->value << '\n';
    cfg.report(*r);
    return {};
}

// 在 x 轴上选一个位置，让它到各个站点的直线距离之和尽量小。
result<void> axis(const arguments& args, const settings& cfg) {
    if (cfg.polish || args.size() < 2 || args[1] != "golden") return errc::invalid_argument;
    auto sites = parse_pairs(args, 2, 256);
    if (!sites) return sites.error();
    auto ends = std::minmax_element(sites->begin(), sites->end());
    opt::bound region{ends.first->first, ends.second->first};
    auto distance = [&](double x) -> result<double> {
        double sum = 0;
        for (auto [u, v] : *sites) sum += std::hypot(x - u, v);
        if (!std::isfinite(sum)) return errc::too_large;
        return sum;
    };
    auto r = opt::golden_section(region, distance, cfg.configure<opt::golden_options>());
    if (!r) return r.error();
    std::cout << std::fixed << std::setprecision(4)
              << "x=" << display(r->best) << " distance=" << r->value << '\n';
    cfg.report(*r);
    return {};
}

// 每个条目只选一次。保留成本更低与收益更高之间的不同取舍。
result<void> trade(const arguments& args, const settings& cfg) {
    if (cfg.polish || args.size() < 3 || args[1] != "nsga2") return errc::invalid_argument;
    if (args.size() - 2 > 32) return errc::too_large;
    std::vector<std::pair<std::uint32_t, std::uint32_t>> items;
    for (std::size_t i = 2; i < args.size(); ++i) {
        const std::string_view s(args[i]);
        const auto sep = s.find(':');
        std::uint32_t cost, gain;
        if (sep == s.npos || !integer(s.substr(0, sep), cost) || !integer(s.substr(sep + 1), gain))
            return errc::invalid_argument;
        items.emplace_back(cost, gain);
    }
    auto objectives = [&](const opt::binary& take) {
        opt::point totals(2);
        for (std::size_t i = 0; i < items.size(); ++i) {
            if (!take[i]) continue;
            totals[0] += items[i].first;
            totals[1] += items[i].second;
        }
        return totals;
    };
    auto o = cfg.configure<opt::nsga_options>();
    o.directions = {opt::goal::minimize, opt::goal::maximize};
    auto r = opt::binary_nsga2(items.size(), objectives, o);
    if (!r) return r.error();
    for (const auto& item : r->front) {
        std::cout << "cost=" << static_cast<std::uint64_t>(item.values[0])
                  << " gain=" << static_cast<std::uint64_t>(item.values[1]) << " take";
        bool any = false;
        for (std::size_t i = 0; i < items.size(); ++i) {
            if (!item.state[i]) continue;
            std::cout << ' ' << i;
            any = true;
        }
        if (!any) std::cout << " -";
        std::cout << '\n';
    }
    if (cfg.stats)
        std::cout << "seed=" << cfg.seed << " evaluations=" << r->evaluations
                  << " front=" << r->front.size() << " stop=budget\n";
    return {};
}

result<void> run(const cpx::args::arguments& args) {
    settings cfg;
    if (auto v = args.get("seed"); v && !integer(*v, cfg.seed)) return errc::invalid_argument;
    if (auto v = args.get("budget"); v && (!integer(*v, cfg.budget) || !cfg.budget))
        return errc::invalid_argument;
    if (cfg.budget > 1'000'000) return errc::too_large;
    cfg.stats = args.has("stats");
    cfg.polish = args.has("polish");
    const auto& fields = args.positionals();
    if (fields.empty()) return balance({"balance", "ga", "8", "7", "6", "5", "4"}, cfg);
    if (fields[0] == "balance") return balance(fields, cfg);
    if (fields[0] == "route") return route(fields, cfg);
    if (fields[0] == "fit") return fit(fields, cfg);
    if (fields[0] == "axis") return axis(fields, cfg);
    if (fields[0] == "trade") return trade(fields, cfg);
    return errc::invalid_argument;
}

} // namespace

int main(int argc, char** argv) {
    auto args = cpx::args::parse_main(argc, argv, {
        {"seed", 's', cpx::args::kind::value}, {"budget", 'b', cpx::args::kind::value},
        {"stats"}, {"polish"}, {"help", 'h'}
    });
    if (args) {
        if (args->has("help")) {
            std::cout << usage;
            return 0;
        }
        auto status = run(*args);
        if (status) return 0;
        if (status.error().code == errc::too_large) {
            std::cerr << "Numeric range or work limit exceeded\n";
            return 1;
        }
    }
    std::cerr << usage;
    return 2;
}
