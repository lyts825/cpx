// algolab 将日程、列表和网络事件转换为 cpx 各算法库的输入。
// algolab converts schedules, lists, and network events into inputs for various cpx algorithm libraries.
#include <cpx/algorithms.hpp>
#include <cpx/process_args.hpp>
#include <charconv>
#include <cstddef>
#include <cstdint>
#include <iostream>
#include <string>
#include <string_view>
#include <system_error>
#include <vector>

namespace {

using arguments = std::vector<std::string>;
using cpx::errc;
using cpx::result;

// 命令行帮助与用法说明。
// Command-line usage text printed on invalid arguments.
constexpr auto usage =
    "Usage: algolab rooms [--] START:END ...\n"
    "       algolab gap [--] START:END WIDTH [BUSY_START:BUSY_END ...]\n"
    "       algolab plan DURATION,... [BEFORE:AFTER[:LAG] ...]\n"
    "       algolab window [--] TARGET VALUE ...\n"
    "       algolab move FIRST:LAST DEST ITEM ...\n"
    "       algolab diff OLD_COUNT [OLD_ITEM ...] [NEW_ITEM ...]\n"
    "       algolab rect BINARY_ROW ...\n"
    "       algolab links N [add:U:V|del:U:V|ask:U:V|size:U|count] ...\n";

// integer 使用 std::from_chars 严格解析完整 token 为整数类型 T，不接受尾随字符或空白。
// Strictly parses the entire token into integer type T via std::from_chars, rejecting trailing characters or whitespace.
template<class T>
bool integer(std::string_view token, T& value) {
    if (token.empty()) return false;
    const auto end = token.data() + token.size();
    const auto parsed = std::from_chars(token.data(), end, value);
    return parsed.ec == std::errc{} && parsed.ptr == end;
}

// 保留空字段，以便拒绝尾随分隔符和缺失的数字。
// split 按指定分隔符切分字符串并保留空字段，便于检测尾随分隔符或缺失数值。
// Splits a string on separator while keeping empty fields so trailing delimiters and missing numbers are rejected.
std::vector<std::string_view> split(std::string_view s, char separator = ':') {
    std::vector<std::string_view> fields;
    for (;;) {
        const auto pos = s.find(separator);
        fields.push_back(s.substr(0, pos));
        if (pos == s.npos) return fields;
        s.remove_prefix(pos + 1);
    }
}

// bounds 解析形如 "FIRST:LAST" 的二元整数区间边界。
// Parses a two-field integer bound pair formatted as "FIRST:LAST".
template<class T>
bool bounds(std::string_view text, T& first, T& last) {
    const auto fields = split(text);
    return fields.size() == 2 && integer(fields[0], first) && integer(fields[1], last);
}

// rooms 解析会议/任务时间区间并计算所需最少房间数及各任务分配的房间编号。
// Parses job intervals and computes the minimum number of rooms plus assigned room IDs.
result<void> rooms(const arguments& args) {
    if (args.size() < 2) return errc::invalid_argument;
    std::vector<cpx::schedule::interval> jobs(args.size() - 1);
    for (std::size_t i = 0; i < jobs.size(); ++i)
        if (!bounds(args[i + 1], jobs[i].start, jobs[i].end)) return errc::invalid_argument;
    auto assigned = cpx::schedule::assign_rooms(jobs);
    if (!assigned) return assigned.error();
    std::cout << "rooms=" << assigned->count << " ids";
    for (auto id : assigned->room) std::cout << ' ' << id;
    std::cout << '\n';
    return {};
}

// gap 在指定时间范围和已占用区间集合中查找首个长度为 WIDTH 的空闲槽位。
// Finds the earliest free slot of length WIDTH within [start, end) avoiding busy intervals.
result<void> gap(const arguments& args) {
    std::int64_t start, end;
    std::uint64_t width;
    if (args.size() < 3 || !bounds(args[1], start, end) || !integer(args[2], width))
        return errc::invalid_argument;
    cpx::rangeset::interval_set busy;
    for (std::size_t i = 3; i < args.size(); ++i) {
        std::int64_t a, b;
        if (!bounds(args[i], a, b) || !busy.add(a, b)) return errc::invalid_argument;
    }
    auto first = busy.first_gap(start, end, width);
    if (!first) return first.error();
    std::cout << "start=" << *first << '\n';
    return {};
}

// plan 解析任务工期与带可选滞后时间的依赖关系，求解关键路径、总工期与各任务松弛时间。
// Parses task durations and dependency edges (with optional lag) to compute the critical path, finish time, and slack.
result<void> plan(const arguments& args) {
    if (args.size() < 2) return errc::invalid_argument;
    std::vector<std::int64_t> duration;
    for (auto field : split(args[1], ',')) {
        std::int64_t value;
        if (!integer(field, value)) return errc::invalid_argument;
        duration.push_back(value);
    }
    // 解析 BEFORE:AFTER[:LAG] 形式的依赖边。
    // Parse dependency constraints formatted as BEFORE:AFTER[:LAG].
    std::vector<cpx::schedule::dependency> deps;
    for (std::size_t i = 2; i < args.size(); ++i) {
        const auto f = split(args[i]);
        cpx::schedule::dependency dep{};
        if ((f.size() != 2 && f.size() != 3) || !integer(f[0], dep.before) ||
            !integer(f[1], dep.after) || (f.size() == 3 && !integer(f[2], dep.lag)))
            return errc::invalid_argument;
        deps.push_back(dep);
    }
    auto timing = cpx::schedule::critical_path(duration, deps);
    if (!timing) return timing.error();
    std::cout << "finish=" << timing->finish << " chain";
    for (auto i : timing->chain) std::cout << ' ' << i;
    std::cout << "\nslack";
    for (auto t : timing->slack) std::cout << ' ' << t;
    std::cout << '\n';
    return {};
}

// window 在整数序列中查找元素之和至少达到 TARGET 的最短连续子数组。
// Finds the shortest contiguous subarray whose sum is at least TARGET.
result<void> window(const arguments& args) {
    std::int64_t target;
    if (args.size() < 3 || !integer(args[1], target)) return errc::invalid_argument;
    std::vector<std::int64_t> data(args.size() - 2);
    for (std::size_t i = 0; i < data.size(); ++i)
        if (!integer(args[i + 2], data[i])) return errc::invalid_argument;
    auto best = cpx::window::shortest_sum_at_least(data, target);
    if (!best) return best.error();
    std::cout << '[' << best->first << ',' << best->last << ")\n";
    return {};
}

// move_items 使用支持区间剪切/插入的索引序列将 [FIRST, LAST) 移动到目标位置 DEST。
// Moves the slice [FIRST, LAST) to destination index DEST using an indexed sequence structure.
result<void> move_items(const arguments& args) {
    std::size_t first, last, dest;
    if (args.size() < 4 || !bounds(args[1], first, last) || !integer(args[2], dest))
        return errc::invalid_argument;
    cpx::sequence::indexed_sequence<std::string> items(arguments(args.begin() + 3, args.end()));
    auto moved = items.splice(first, last, dest);
    if (!moved) return moved.error();
    std::cout << "items";
    items.for_each([](const auto& item) { std::cout << ' ' << item; });
    std::cout << '\n';
    return {};
}

// 每个参数是一个完整的词条，中文及含空格的条目都可以作为一个单位比较。
// diff 计算旧列表与新列表之间的最小编辑脚本；每个 CLI 参数都视作独立的完整条目（支持中文和空格）。
result<void> diff(const arguments& args) {
    std::size_t count;
    if (args.size() < 2 || !integer(args[1], count) || count > args.size() - 2)
        return errc::invalid_argument;
    auto mid = args.begin() + 2 + count;
    auto edits = cpx::diff::between(arguments(args.begin() + 2, mid), arguments(mid, args.end()));
    if (!edits) return edits.error();
    for (const auto& edit : *edits) {
        using op = cpx::diff::operation;
        const char sign = edit.op == op::keep ? '=' : edit.op == op::insert ? '+' : '-';
        for (const auto& item : edit.data) std::cout << sign << ' ' << item << '\n';
    }
    return {};
}

// rect 解析 0/1 字符矩阵并计算全为 1 的最大子矩形及其行列范围。
// Parses a binary 0/1 matrix and finds the largest all-1s rectangle with its row/column bounds.
result<void> rect(const arguments& args) {
    if (args.size() < 2) return errc::invalid_argument;
    cpx::matrix::mask cells(args.size() - 1);
    for (std::size_t i = 1; i < args.size(); ++i) {
        if (args[i].empty()) return errc::invalid_argument;
        for (char c : args[i]) {
            if (c != '0' && c != '1') return errc::invalid_argument;
            cells[i - 1].push_back(c == '1');
        }
    }
    auto box = cpx::matrix::largest_rectangle(cells);
    if (!box) return box.error();
    std::cout << "area=" << box->area() << " rows=[" << box->top << ',' << box->bottom
              << ") cols=[" << box->left << ',' << box->right << ")\n";
    return {};
}

// links 离线处理动态图的加边、删边与连通性查询事件序列并输出查询结果。
// Evaluates an offline timeline of dynamic-graph edge additions, removals, and connectivity queries.
result<void> links(const arguments& args) {
    using namespace cpx::timeline;
    std::size_t vertices;
    if (args.size() < 3 || !integer(args[1], vertices)) return errc::invalid_argument;
    // 限制命令行输入可触发的内存分配。
    // Cap vertex count to bound memory allocation triggered by CLI input.
    if (vertices > 1'000'000) return errc::too_large;
    std::vector<event> events;
    for (std::size_t i = 2; i < args.size(); ++i) {
        const auto f = split(args[i]);
        std::size_t a, b;
        if (args[i] == "count") events.push_back({action::components});
        else if (f.size() == 2 && f[0] == "size" && integer(f[1], a))
            events.push_back({action::component_size, a});
        else if (f.size() == 3 && integer(f[1], a) && integer(f[2], b)) {
            if (f[0] == "add") events.push_back({action::add, a, b});
            else if (f[0] == "del") events.push_back({action::remove, a, b});
            else if (f[0] == "ask") events.push_back({action::connected, a, b});
            else return errc::invalid_argument;
        } else return errc::invalid_argument;
    }
    auto answers = evaluate(vertices, events);
    if (!answers) return answers.error();
    if (answers->empty()) return errc::invalid_argument;
    std::cout << "answers";
    for (auto answer : *answers) std::cout << ' ' << answer.value;
    std::cout << '\n';
    return {};
}

// run 分发各算法子命令；无参调用时运行内置 rooms 示例以便快速演示。
// Dispatches subcommands; runs a built-in rooms example when invoked without arguments.
result<void> run(const arguments& args) {
    if (args.empty()) return rooms({"rooms", "1:4", "2:5", "4:7", "7:9"});
    if (args[0] == "rooms") return rooms(args);
    if (args[0] == "gap") return gap(args);
    if (args[0] == "plan") return plan(args);
    if (args[0] == "window") return window(args);
    if (args[0] == "move") return move_items(args);
    if (args[0] == "diff") return diff(args);
    if (args[0] == "rect") return rect(args);
    if (args[0] == "links") return links(args);
    return errc::invalid_argument;
}

} // namespace (匿名命名空间结束 / end anonymous namespace)

// main 解析参数并将业务错误（无解、超限、环/无效删边）映射到退出码 1，语法错误映射到退出码 2。
// Entry point mapping infeasible/limit/invalid-data errors to exit code 1 and CLI syntax errors to exit code 2.
int main(int argc, char** argv) {
    auto args = cpx::args::parse_main(argc, argv, {});
    if (args) {
        auto status = run(args->positionals());
        if (status) return 0;
        if (status.error().code == errc::not_found) {
            std::cerr << "No interval meets the request\n";
            return 1;
        }
        if (status.error().code == errc::too_large) {
            std::cerr << "Numeric range or work limit exceeded\n";
            return 1;
        }
        if (status.error().code == errc::invalid_data) {
            std::cerr << (args->positionals().front() == "plan" ?
                          "Cyclic task dependencies\n" : "Cannot remove an inactive edge\n");
            return 1;
        }
    }
    std::cerr << usage;
    return 2;
}
