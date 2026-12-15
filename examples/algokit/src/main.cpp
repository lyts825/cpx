#include <cpx/algorithms.hpp>
#include <cpx/process_args.hpp>
#include <charconv>
#include <cstddef>
#include <cstdint>
#include <iostream>
#include <map>
#include <string>
#include <string_view>
#include <system_error>
#include <utility>
#include <vector>

namespace {

using arguments = std::vector<std::string>;
using cpx::errc;
using cpx::result;

constexpr auto usage =
    "Usage: algokit [series [--] N ...]\n"
    "       algokit route START END FROM:TO:COST ...\n"
    "       algokit find TEXT PATTERN ...\n"
    "       algokit hull [--] X:Y ...\n"
    "       algokit factor N\n";

template<class T>
bool integer(std::string_view token, T& value) {
    if (token.empty()) return false;
    auto end = token.data() + token.size();
    auto parsed = std::from_chars(token.data(), end, value);
    return parsed.ec == std::errc{} && parsed.ptr == end;
}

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

result<void> route(const arguments& args) {
    if (args.size() < 4) return errc::invalid_argument;
    std::map<std::string, std::size_t> ids;
    arguments labels;
    auto vertex = [&](const std::string& name) {
        auto [it, added] = ids.emplace(name, labels.size());
        if (added) labels.push_back(name);
        return it->second;
    };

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

result<void> hull(const arguments& args) {
    if (args.size() < 2) return errc::invalid_argument;
    std::vector<cpx::geometry::point> points;
    for (std::size_t i = 1; i < args.size(); ++i) {
        std::string_view s = args[i];
        const auto p = s.find(':');
        cpx::geometry::point v;
        if (p == s.npos || !integer(s.substr(0, p), v.x) || !integer(s.substr(p + 1), v.y))
            return errc::invalid_argument;
        points.push_back(v);
    }
    const auto polygon = cpx::geometry::convex_hull(std::move(points));
    std::cout << "area=" << static_cast<double>(cpx::geometry::polygon_area(polygon)) << " hull";
    for (auto v : polygon) std::cout << ' ' << v.x << ':' << v.y;
    std::cout << '\n';
    return {};
}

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

result<void> run(const arguments& args) {
    if (args.empty()) return series({"series", "4", "-2", "7", "2", "-1", "3"});
    if (args[0] == "series") return series(args);
    if (args[0] == "route") return route(args);
    if (args[0] == "find") return find_matches(args);
    if (args[0] == "hull") return hull(args);
    if (args[0] == "factor") return factor(args);
    return errc::invalid_argument;
}

} // namespace

int main(int argc, char** argv) {
    auto args = cpx::args::parse_main(argc, argv, {});
    if (args) {
        auto status = run(args->positionals());
        if (status) return 0;
        if (status.error().code == errc::not_found) {
            std::cerr << "No route between those vertices\n";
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
