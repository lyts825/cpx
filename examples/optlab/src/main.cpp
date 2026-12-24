// optlab 演示任务分配、路线排序、参数拟合、选址和多目标取舍。
// optlab example demonstrates task balancing, route ordering, curve fitting, 1D site selection, and multi-objective trade-offs.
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
#include <type_traits>
#include <utility>
#include <vector>

namespace {

namespace opt = cpx::optimize;
using cpx::errc;
using cpx::result;
using arguments = std::vector<std::string>;

// 命令行帮助与用法说明。
// Command-line usage text printed for --help and invalid arguments.
constexpr auto usage =
    "Usage: optlab [--seed N] [--budget N] [--stats] COMMAND\n"
    "  balance ga|sa|tabu|ce DURATION ...\n"
    "  route ants|ga|sa|tabu|2opt [--polish] [--] X:Y X:Y ...\n"
    "  fit ga|sa|de|pso|nm|bees|ce|cma|pattern|gd|adam LIMIT [--polish] [--] X:Y X:Y ...\n"
    "  axis golden [--] X:Y X:Y ...\n"
    "  trade nsga2 COST:GAIN ...\n";

// integer 使用 std::from_chars 严格解析完整字符串为整数类型 T。
// Strictly parses the entire string into integer type T using std::from_chars.
template<class T>
bool integer(std::string_view s, T& value) {
    if (s.empty()) return false;
    const auto end = s.data() + s.size();
    const auto parsed = std::from_chars(s.data(), end, value);
    return parsed.ec == std::errc{} && parsed.ptr == end;
}

// number 解析有限浮点数并拒绝前导/尾随空白、非法字符或数值溢出。
// Parses a finite floating-point number, rejecting whitespace, disallowed characters, or range overflow.
bool number(const std::string& s, double& out) {
    if (s.empty() || s.find_first_not_of("0123456789+-.eE") != s.npos) return false;
    char* end = nullptr;
    errno = 0;
    out = std::strtod(s.c_str(), &end);
    return end == s.c_str() + s.size() && errno != ERANGE && std::isfinite(out);
}

// 二维浮点坐标点列表类型别名。
// Type alias for a list of 2D floating-point coordinate pairs.
using samples = std::vector<std::pair<double, double>>;

// parse_pairs 从 args[first..] 解析最多 limit 个形如 "X:Y" 的坐标对（至少 2 个）。
// Parses between 2 and limit "X:Y" coordinate pairs starting at args[first].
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

// settings 保存全局随机种子、评估预算、统计输出与局部精修开关。
// Holds global RNG seed, evaluation budget, stats printing, and local polish configuration.
struct settings {
    std::uint64_t seed = 0;
    std::size_t budget = 10'000;
    bool stats = false, polish = false;

    // configure 将通用随机种子和评估预算填充到具体求解器选项结构体。
    // Populates seed and max_evaluations on a solver-specific options struct.
    template<class T>
    T configure() const {
        T options;
        options.seed = seed;
        options.max_evaluations = budget;
        return options;
    }

    // report 在启用 --stats 时打印随机种子、评估次数、最佳解出现位置和停止原因。
    // Prints seed, evaluation count, best evaluation index, and stop reason when --stats is enabled.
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

    // reserve 在开启 --polish 时为第二阶段局部搜索预留预算（总预算的 20%，上限 500）。
    // Reserves budget for the optional second-stage local polish (20% of budget, capped at 500).
    std::size_t reserve() const {
        return polish ? (std::min)(budget / 5, std::size_t{500}) : 0;
    }
};

// 两段搜索共用总预算。第二段的起点评估也计入总数。
// combine 合并全局搜索与局部精修两个阶段的结果，保留更优解并累加总评估与迭代次数。
// Merges global and local polish solution records, keeping the better objective value and accumulating counts.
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

// display 将极接近零的浮点值规范化为 0.0，避免打印 "-0.0000"。
// Snaps near-zero floating-point values to +0.0 to avoid displaying "-0.0000".
double display(double x) { return std::abs(x) < 0.00005 ? 0.0 : x; }

// 每一位表示一项任务交给哪台机器。总时长为奇数时，最小负载差至少为 1。
// balance 使用遗传/退火/禁忌/交叉熵等二进制优化器将任务划分为两台机器以最小化负载差。
// Partitions jobs across two machines using binary optimizers (ga/sa/tabu/ce) to minimize load imbalance.
result<void> balance(const arguments& args, const settings& cfg) {
    if (args.size() < 3 || cfg.polish) return errc::invalid_argument;
    if (args.size() - 2 > 256) return errc::too_large;
    std::vector<std::uint32_t> jobs(args.size() - 2);
    std::int64_t total = 0;
    for (std::size_t i = 0; i < jobs.size(); ++i) {
        if (!integer(args[i + 2], jobs[i]) || !jobs[i]) return errc::invalid_argument;
        total += jobs[i];
    }
    // 目标函数：计算两种任务分配的绝对时长差。
    // Objective function computing the absolute load difference between the two machines.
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
    // Always print the partition containing job 0 first for canonical output.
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

// route 求解欧氏旅行商问题（TSP），支持蚁群、遗传、退火、禁忌和 2-opt 及可选 2-opt 精修。
// Solves Euclidean TSP using ants/ga/sa/tabu/2opt with an optional 2-opt local polish phase.
result<void> route(const arguments& args, const settings& cfg) {
    if (args.size() < 2 || (cfg.polish && (cfg.budget < 5 || args[1] == "2opt")))
        return errc::invalid_argument;
    auto cities = parse_pairs(args, 2, 64);
    if (!cities) return cities.error();
    const auto n = cities->size();
    // 预计算对称欧氏距离矩阵并记录最大边长作为退火初温参考。
    // Precompute the symmetric Euclidean distance matrix and maximum edge length for SA temperature scaling.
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
            // 模拟退火邻域操作：随机反转一段子路径（2-opt 翻转）。
            // Simulated annealing move: reverse a random tour segment (2-opt flip).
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
    // Canonicalize the symmetric cycle to start at city 0 with the smaller neighbor second.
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
// fit 在 [-LIMIT, LIMIT]^2 范围内用多种连续/梯度优化器最小化线性回归均方误差。
// Fits y = ax + b by minimizing MSE over [-LIMIT, LIMIT]^2 using derivative-free or gradient optimizers, with optional Nelder-Mead polish.
result<void> fit(const arguments& args, const settings& cfg) {
    double limit;
    if (args.size() < 3 || !number(args[2], limit) || limit <= 0) return errc::invalid_argument;
    if (cfg.polish && (args[1] == "nm" || cfg.budget < 5)) return errc::invalid_argument;
    auto data = parse_pairs(args, 3, 256);
    if (!data) return data.error();
    opt::box domain{{-limit, limit}, {-limit, limit}};
    // 无导数算法用 double 计算，投影梯度法与 Adam 传入可求导变量。
    // 中间值和累加器要保留输入的标量类型，样本仍是普通 double。
    // Generic lambda: derivative-free solvers pass double while projected_gradient/adam pass differentiable scalars.
    auto error = [&](const auto& p) {
        std::decay_t<decltype(p[0])> sum = 0;
        for (auto [x, y] : *data) {
            const auto delta = p[0] * x + p[1] - y;
            sum += delta * delta;
        }
        return sum / data->size();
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
            return opt::projected_gradient(domain, error, primary.configure<opt::gradient_options>());
        if (args[1] == "adam") return opt::adam(domain, error, primary.configure<opt::adam_options>());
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
// axis 使用黄金分割法在一维 x 轴区间内最小化到所有站点的欧氏距离之和。
// Uses golden-section search along the x-axis to minimize the sum of Euclidean distances to all sites.
result<void> axis(const arguments& args, const settings& cfg) {
    if (cfg.polish || args.size() < 2 || args[1] != "golden") return errc::invalid_argument;
    auto sites = parse_pairs(args, 2, 256);
    if (!sites) return sites.error();
    auto ends = std::minmax_element(sites->begin(), sites->end());
    opt::bound region{ends.first->first, ends.second->first};
    // 累加点 (x, 0) 到每个站点的直线距离并检查溢出。
    // Sum Euclidean distances from (x, 0) to each site and guard against non-finite overflow.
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
// trade 使用 NSGA-II 求解最小化成本、最大化收益的双目标帕累托前沿。
// Uses NSGA-II to compute the Pareto front balancing minimum cost against maximum gain over binary item selections.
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
    // 返回二维目标向量：{总成本, 总收益}。
    // Evaluate the 2-objective vector: {total cost, total gain}.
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

// run 解析全局选项并分发至各优化子命令；无位置参数时运行内置 balance 示例。
// Parses global flags and dispatches to optimization subcommands; runs a default balance sample when empty.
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

} // namespace (匿名命名空间结束 / end anonymous namespace)

// main 解析命令行选项，处理 --help，并把数值/预算失败映射为退出码 1、语法错误映射为退出码 2。
// Entry point parsing flags, handling --help, and mapping numeric/budget errors to exit 1 and usage errors to exit 2.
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
        // 参数格式已在入口检查。目标值或梯度超出浮点范围也属于计算失败。
        // Input formats were already checked; out-of-range objectives or gradients also count as compute failures.
        if (status.error().code == errc::too_large || status.error().code == errc::invalid_data) {
            std::cerr << "Numeric range or work limit exceeded\n";
            return 1;
        }
    }
    std::cerr << usage;
    return 2;
}
