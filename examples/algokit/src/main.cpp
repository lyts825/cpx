// algokit 示例汇总演示 cpx::algorithms 套件中各子库的典型命令行用法。
// algokit example showcases typical CLI usage across sub-libraries in the cpx::algorithms suite.
#include <cpx/algorithms.hpp>
#include <cpx/process_args.hpp>
#include <charconv>
#include <cstddef>
#include <cstdint>
#include <iostream>
#include <map>
#include <optional>
#include <string>
#include <string_view>
#include <system_error>
#include <utility>
#include <vector>

namespace {

using arguments = std::vector<std::string>;
using cpx::errc;
using cpx::result;

// 命令行帮助与用法说明。
// Command-line usage text printed for invalid invocations.
constexpr auto usage =
    "Usage: algokit [series [--] N ...]\n"
    "       algokit route START END FROM:TO:COST ...\n"
    "       algokit find TEXT PATTERN ...\n"
    "       algokit hull [--] X:Y ...\n"
    "       algokit factor N\n"
    "       algokit median WIDTH [--] N ...\n"
    "       algokit assign [--] C1,C2,... ...\n"
    "       algokit nearest [--] X:Y K X:Y ...\n"
    "       algokit subset TARGET N ...\n"
    "       algokit grid ROW ...\n";

// integer 使用 std::from_chars 严格解析完整 token 为整数类型 T，不接受尾随字符或空白。
// Strictly parses the entire token into integer type T using std::from_chars, rejecting trailing characters or whitespace.
template<class T>
bool integer(std::string_view token, T& value) {
    if (token.empty()) return false;
    auto end = token.data() + token.size();
    auto parsed = std::from_chars(token.data(), end, value);
    return parsed.ec == std::errc{} && parsed.ptr == end;
}

// series 统计整数序列的去重数量、总和、均值、最大子数组、前 3 大元素和最长递增子序列。
// Computes distinct count, sum, mean, maximum subarray, top-3 elements, and longest increasing subsequence for an integer series.
result<void> series(const arguments& args) {
    if (args.size() < 2) return errc::invalid_argument;
    std::vector<std::int64_t> values;
    cpx::tree::ordered_set<std::int64_t> unique;
    cpx::stats::moments stats;
    for (std::size_t i = 1; i < args.size(); ++i) {
        std::int64_t x;
        if (!integer(args[i], x)) return errc::invalid_argument;
        values.push_back(x);
        unique.insert(x);
        auto status = stats.add(static_cast<double>(x));
        if (!status) return status.error();
    }
    // 构建前缀和并计算总和、均值与最大子数组和。
    // Build prefix sums and compute total, mean, and maximum subarray sum.
    auto sums = cpx::range::prefix_sums::build(values);
    if (!sums) return sums.error();
    auto total = sums->sum(0, values.size());
    auto mean = stats.mean();
    auto best = cpx::dp::max_subarray(values);
    if (!total || !mean || !best) return errc::too_large;

    std::cout << "count=" << values.size() << " distinct=" << unique.size()
              << " sum=" << *total << " mean=" << *mean
              << "\nbest=[" << best->start << ',' << best->end << ") sum=" << best->sum;
    std::cout << "\ntop";
    for (auto i : cpx::algo::top_k_indices(values, 3)) std::cout << ' ' << values[i];
    std::cout << "\nincreasing";
    for (auto i : cpx::dp::longest_increasing_subsequence(values)) std::cout << ' ' << values[i];
    std::cout << '\n';
    return {};
}

// route 将命名顶点映射为连续整数编号，构建非负权有向图并用 Dijkstra 求解最短路径。
// Maps named vertices to contiguous IDs, builds a non-negative weighted directed graph, and runs Dijkstra's shortest path.
result<void> route(const arguments& args) {
    if (args.size() < 4) return errc::invalid_argument;
    std::map<std::string, std::size_t> ids;
    arguments labels;
    // 为首次出现的顶点名分配连续整数编号并保存反向标签。
    // Assign a contiguous integer ID to each vertex name on first sight and store its label.
    auto vertex = [&](const std::string& name) {
        auto [it, added] = ids.emplace(name, labels.size());
        if (added) labels.push_back(name);
        return it->second;
    };

    // 解析每条 FROM:TO:COST 边，要求端点非空且权值为非负整数。
    // Parse each FROM:TO:COST edge, requiring non-empty endpoints and a non-negative integer weight.
    std::vector<cpx::graph::edge> edges;
    for (std::size_t i = 3; i < args.size(); ++i) {
        const auto& s = args[i];
        auto p = s.find(':');
        if (!p || p == std::string::npos) return errc::invalid_argument;
        auto q = s.find(':', p + 1);
        std::int64_t cost;
        if (q == std::string::npos || q == p + 1 ||
            !integer(std::string_view(s).substr(q + 1), cost) || cost < 0)
            return errc::invalid_argument;
        edges.push_back({vertex(s.substr(0, p)), vertex(s.substr(p + 1, q - p - 1)), cost});
    }
    auto start = ids.find(args[1]), end = ids.find(args[2]);
    if (start == ids.end() || end == ids.end()) return errc::not_found;
    cpx::graph::adjacency_list g(labels.size());
    for (auto e : edges) {
        auto id = g.add_edge(e.from, e.to, e.weight);
        if (!id) return id.error();
    }
    auto paths = cpx::graph::dijkstra(g, start->second);
    if (!paths) return paths.error();
    auto path = paths->path_to(end->second);
    if (!path) return path.error();
    std::cout << "cost=" << *paths->distance[end->second] << " path";
    for (auto v : *path) std::cout << ' ' << labels[v];
    std::cout << '\n';
    return {};
}

// find_matches 使用多模式自动机在一次扫描中定位文本里所有模式串的字节偏移。
// Uses a multi-pattern automaton to locate byte offsets of all patterns in a single pass over the text.
result<void> find_matches(const arguments& args) {
    if (args.size() < 3) return errc::invalid_argument;
    auto matcher = cpx::match::multi_pattern::build(arguments(args.begin() + 2, args.end()));
    if (!matcher) return matcher.error();
    auto hits = matcher->search(args[1]);
    if (!hits) return hits.error();
    std::cout << "hits=" << hits->size() << '\n';
    for (auto hit : *hits)
        std::cout << "byte=" << hit.offset << " pattern=" << args[hit.pattern + 2] << '\n';
    return {};
}

// parse_point 解析形如 "X:Y" 的二维整数坐标。
// Parses a 2D integer coordinate formatted as "X:Y".
bool parse_point(std::string_view token, cpx::geometry::point& point) {
    const auto split = token.find(':');
    return split != token.npos && integer(token.substr(0, split), point.x) &&
           integer(token.substr(split + 1), point.y);
}

// hull 计算输入点集的凸包及其面积。
// Computes the convex hull of the input points and prints its area and ordered vertices.
result<void> hull(const arguments& args) {
    if (args.size() < 2) return errc::invalid_argument;
    std::vector<cpx::geometry::point> points;
    for (std::size_t i = 1; i < args.size(); ++i) {
        cpx::geometry::point v;
        if (!parse_point(args[i], v)) return errc::invalid_argument;
        points.push_back(v);
    }
    const auto polygon = cpx::geometry::convex_hull(std::move(points));
    std::cout << "area=" << static_cast<double>(cpx::geometry::polygon_area(polygon)) << " hull";
    for (auto v : polygon) std::cout << ' ' << v.x << ':' << v.y;
    std::cout << '\n';
    return {};
}

// factor 对正整数进行质因数分解并按 prime^exponent 形式输出。
// Factorizes a positive integer into primes and outputs terms in prime^exponent form.
result<void> factor(const arguments& args) {
    std::uint64_t n;
    if (args.size() != 2 || !integer(args[1], n) || !n) return errc::invalid_argument;
    auto factors = cpx::number::factorize(n);
    if (!factors) return factors.error();
    std::cout << n << " = ";
    if (n == 1) std::cout << '1';
    bool first = true;
    for (auto f : *factors) {
        if (!first) std::cout << " * ";
        std::cout << f.prime;
        if (f.exponent > 1) std::cout << '^' << f.exponent;
        first = false;
    }
    std::cout << '\n';
    return {};
}

// median 维护固定宽度的滑动窗口中位数；偶数宽度时同时输出下中位数和上中位数。
// Tracks sliding-window medians for a fixed width; outputs both lower and upper medians for even widths.
result<void> median(const arguments& args) {
    std::size_t width;
    if (args.size() < 3 || !integer(args[1], width) || !width || width > args.size() - 2)
        return errc::invalid_argument;
    std::vector<std::int64_t> data(args.size() - 2);
    for (std::size_t i = 0; i < data.size(); ++i)
        if (!integer(args[i + 2], data[i])) return errc::invalid_argument;

    cpx::collections::median_set<std::int64_t> window;
    std::cout << "median";
    for (std::size_t i = 0; i < data.size(); ++i) {
        if (i >= width) window.erase_one(data[i - width]);
        window.insert(data[i]);
        if (window.size() != width) continue;
        std::cout << ' ' << *window.lower_median();
        if (width % 2 == 0) std::cout << ':' << *window.upper_median();
    }
    std::cout << '\n';
    return {};
}

// assign 解析逗号分隔的代价矩阵行并求解最小代价指派方案。
// Parses comma-separated cost matrix rows and solves the minimum-cost assignment problem.
result<void> assign(const arguments& args) {
    if (args.size() < 2) return errc::invalid_argument;
    std::vector<std::vector<std::int64_t>> costs;
    for (std::size_t i = 1; i < args.size(); ++i) {
        std::string_view row = args[i];
        costs.emplace_back();
        for (;;) {
            const auto split = row.find(',');
            std::int64_t value;
            if (!integer(row.substr(0, split), value)) return errc::invalid_argument;
            costs.back().push_back(value);
            if (split == row.npos) break;
            row.remove_prefix(split + 1);
        }
    }
    auto plan = cpx::assignment::minimum_cost(costs);
    if (!plan) return plan.error();
    std::cout << "cost=" << plan->cost << " columns";
    for (auto col : plan->column) std::cout << ' ' << col;
    std::cout << '\n';
    return {};
}

// nearest 基于 KD 树查询距离指定坐标最近的 K 个点索引。
// Queries the K nearest point indices to a target coordinate using a KD-tree.
result<void> nearest(const arguments& args) {
    cpx::geometry::point query;
    std::size_t count;
    if (args.size() < 4 || !parse_point(args[1], query) || !integer(args[2], count) || !count)
        return errc::invalid_argument;
    std::vector<cpx::geometry::point> points(args.size() - 3);
    for (std::size_t i = 0; i < points.size(); ++i)
        if (!parse_point(args[i + 3], points[i])) return errc::invalid_argument;
    cpx::spatial::kd_tree tree(points);
    std::cout << "indices";
    for (auto i : tree.k_nearest(query, count)) std::cout << ' ' << i;
    std::cout << '\n';
    return {};
}

// subset 使用位集动态规划判定是否存在元素之和恰好等于 TARGET 的子集。
// Uses bitset dynamic programming to check whether any subset sums exactly to TARGET.
result<void> subset(const arguments& args) {
    std::size_t target;
    if (args.size() < 2 || !integer(args[1], target)) return errc::invalid_argument;
    std::vector<std::size_t> weights(args.size() - 2);
    for (std::size_t i = 0; i < weights.size(); ++i)
        if (!integer(args[i + 2], weights[i])) return errc::invalid_argument;
    auto possible = cpx::bits::subset_sum(weights, target);
    if (!possible) return possible.error();
    std::cout << (*possible ? "yes\n" : "no\n");
    return {};
}

// grid 解析字符网格（S 起点、G 终点、. 代价 1、# 障碍 -1、0-9 对应数字代价）并求解最短路径。
// Parses a character grid (S start, G goal, '.' cost 1, '#' wall -1, '0'-'9' digit cost) and finds the shortest path.
result<void> grid(const arguments& args) {
    std::optional<cpx::grid::cell> start, goal;
    std::vector<std::vector<std::int64_t>> costs;
    for (std::size_t i = 1; i < args.size(); ++i) {
        auto& row = costs.emplace_back();
        for (char c : args[i]) {
            if (c == 'S' || c == 'G') {
                auto& endpoint = c == 'S' ? start : goal;
                // 起点和终点各只允许出现一次。
                // Allow exactly one start cell and one goal cell.
                if (endpoint) return errc::invalid_argument;
                endpoint = cpx::grid::cell{i - 1, row.size()};
                row.push_back(1);
            } else if (c == '.') row.push_back(1);
            else if (c == '#') row.push_back(-1);
            else if (c >= '0' && c <= '9') row.push_back(c - '0');
            else return errc::invalid_argument;
        }
    }
    if (!start || !goal) return errc::invalid_argument;
    auto map = cpx::grid::cost_map::build(costs);
    if (!map) return map.error();
    auto path = map->shortest_path(*start, *goal);
    if (!path) return path.error();
    std::cout << "cost=" << path->cost << " path";
    for (auto p : path->cells) std::cout << ' ' << p.row << ':' << p.column;
    std::cout << '\n';
    return {};
}

// run 分发子命令；不带参数时运行一组内置示例数据以便直接体验输出。
// Dispatches subcommands; runs a built-in series sample when invoked with no arguments.
result<void> run(const arguments& args) {
    if (args.empty()) return series({"series", "4", "-2", "7", "2", "-1", "3"});
    if (args[0] == "series") return series(args);
    if (args[0] == "route") return route(args);
    if (args[0] == "find") return find_matches(args);
    if (args[0] == "hull") return hull(args);
    if (args[0] == "factor") return factor(args);
    if (args[0] == "median") return median(args);
    if (args[0] == "assign") return assign(args);
    if (args[0] == "nearest") return nearest(args);
    if (args[0] == "subset") return subset(args);
    if (args[0] == "grid") return grid(args);
    return errc::invalid_argument;
}

} // namespace (匿名命名空间结束 / end anonymous namespace)

// main 统一将业务无解/超限映射到退出码 1，将参数格式错误映射到退出码 2 并打印用法。
// Entry point mapping infeasible or limit errors to exit code 1 and malformed arguments to exit code 2 with usage text.
int main(int argc, char** argv) {
    auto args = cpx::args::parse_main(argc, argv, {});
    if (args) {
        auto status = run(args->positionals());
        if (status) return 0;
        if (status.error().code == errc::not_found) {
            const auto& mode = args->positionals().front();
            if (mode == "assign") std::cerr << "Too few columns for a complete assignment\n";
            else if (mode == "grid") std::cerr << "No route through the grid\n";
            else std::cerr << "No route between those vertices\n";
            return 1;
        }
        if (status.error().code == errc::too_large) {
            std::cerr << "Numeric range or work limit exceeded\n";
            return 1;
        }
    }
    std::cerr << usage;
    return 2;
}
