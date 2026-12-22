# 算法与数据结构

[配方与平台](README.md#packages) · [Wasm 限制](README.md#wasm-limits) · [应用库和示例](../README.md#libraries)

在已有的 cpx 工程里运行以下命令，安装全部算法库。源文件中包含 `<cpx/algorithms.hpp>` 即可使用全部 35 个子库。本页列出最初的 10 个库，另见[扩展算法与数据结构](ADVANCED.md)、[实用算法与数据结构](PRACTICAL.md)、[优化算法](OPTIMIZE.md)和[自动求导](AUTODIFF.md)。

```sh
cpx add cpx/algorithms --offline
```

只需要最短路和区间查询时，运行 `cpx add cpx/graph cpx/range --offline`，分别包含 `<cpx/graph.hpp>` 和 `<cpx/range.hpp>`。cpx 会解析公开依赖。整包当前为 0.6.0 修订 1，`optimize` 为 0.3.0 修订 1，其余 34 个子库为 0.1.0 修订 1。各包均为 C++17 头文件库，支持三个原生目标和两种 Wasm 目标。可在命令行运行 [algokit](../examples/algokit/README.md)、[algolab](../examples/algolab/README.md) 或 [optlab](../examples/optlab/README.md) 处理自己的数据。

| 任务 | 包和命名空间 | 常用接口 |
| --- | --- | --- |
| 排名、选前 k 项、滑动窗口 | [`cpx/algo`](#algo) · `cpx::algo` | `argsort`、`top_k_indices`、`window_extrema` |
| 缓存、排队、合并集合 | [`cpx/ds`](#ds) · `cpx::ds` | `lru_cache`、`ring_queue`、`indexed_heap`、`disjoint_set` |
| 区间查询、单点更新 | [`cpx/range`](#range) · `cpx::range` | `fenwick`、`segment_tree`、`sparse_table` |
| 动态排名、组织层级 | [`cpx/tree`](#tree) · `cpx::tree` | `ordered_set`、`ancestor_table` |
| 依赖排序、路线、流量分配 | [`cpx/graph`](#graph) · `cpx::graph` | `topological_sort`、`dijkstra`、`max_flow` |
| 搜索、前缀补全 | [`cpx/match`](#match) · `cpx::match` | `find_all`、`multi_pattern`、`trie` |
| 比对、装箱、任务排期 | [`cpx/dp`](#dp) · `cpx::dp` | `edit_distance`、`knapsack`、`weighted_schedule` |
| 素数、取模、组合数 | [`cpx/number`](#number) · `cpx::number` | `is_prime`、`pow_mod`、`binomial` |
| 相交、边界、包围区域 | [`cpx/geometry`](#geometry) · `cpx::geometry` | `segments_intersect`、`point_in_polygon`、`convex_hull` |
| 批次汇总、分布、趋势 | [`cpx/stats`](#stats) · `cpx::stats` | `moments`、`quantile`、`moving_average`、`fit_line` |

所有下标从 0 开始。序列区间 `[first, last)` 包含 `first`，到 `last` 前结束。图中的顶点和边、匹配模式、任务和物品均使用原始编号。需要比较器的接口要求严格弱序。同一批记录可通过返回的下标重排，无需把业务字段复制到库里。

对返回 [`cpx::result<T>`](core/include/cpx/result.hpp) 的接口，先判断是否成功，再用 `*r` 或 `r->` 读取结果。失败时检查 `r.error().code`。`invalid_argument` 表示参数越界或格式不符合要求，`invalid_data` 表示输入结构不符合算法要求，`not_found` 表示无解或没有可用数据，`too_large` 表示运算超出表示范围或超过指定上限。`result<bool>` 成功且 `*r == false` 仍是正常结果。

库不主动抛出异常。容器分配和自定义比较器沿用 C++ 标准库及调用方自身的行为。规模上限用于限制计算量或输出量，不保证剩余内存充足。处理外部输入时，先限制元素和字节数量，尤其在 Wasm 中。

<a id="algo"></a>

## 排名与序列

按分数从高到低选两行。分数相同时保留原顺序。宽度为 3 的窗口也返回原下标，便于取回同一行的其他字段。

```cpp
#include <cpx/algo.hpp>
#include <functional>
#include <iostream>
#include <vector>

int main() {
    std::vector<int> scores{7, 9, 9, 3, 8};
    auto top = cpx::algo::top_k_indices(scores, 2);
    auto peaks = cpx::algo::window_extrema(scores, 3, std::greater<>{});
    if (!peaks) return 1;
    for (auto i : top) std::cout << i << ' ';      // 1 2
    std::cout << '\n';
    for (auto i : *peaks) std::cout << i << ' ';   // 1 1 2
}
```

| 接口 | 约定 | 时间 |
| --- | --- | --- |
| `first_true(n, pred)` | 在先假后真的谓词中找第一个真值，全假返回 n | O(log n) |
| `bounds(sorted, key, before)` | 在同序排列的数组中找等值区间，缺失时两端为插入位置 | O(log n) |
| `argsort(data, before)`、`compress(data, before)` | 默认升序。前者返回稳定排序的下标，后者返回去重后的 `keys` 和每项的 `ranks` | O(n log n) |
| `top_k_indices(data, k, before)` | 默认选最大的 k 项，k 超过长度时返回全部，额外空间 O(min(k, n)) | O(n log(k + 1))，k 为 0 时直接返回 |
| `kth(data, index, before)` | 在副本中选取排序后位于 index 的值，默认升序 | 平均 O(n) |
| `radix_sort(values)` | 原地写回稳定排序结果，支持非布尔整数，含负数。另用一个等长缓冲区 | 固定整数宽度下 O(n) |
| `window_extrema(data, width, before)` | 默认取最小值，值相同时取最早下标。宽度为 1 至 n | O(n) |
| `inversion_count(data, before)` | 统计严格逆序的下标对，返回 64 位无符号计数 | O(n log n) |
| `majority_index(data)` | 返回出现次数超过半数的元素的一个下标，无多数元素时返回 `std::nullopt` | O(n) |

<a id="ds"></a>

## 常用容器

- `ring_queue<T>(capacity)` 是定长先进先出队列，支持只能移动的值。`try_push` 和 `try_emplace` 在队满时返回 `false`。`front` 返回只读指针，`pop` 返回 `std::optional<T>`，均为 O(1)。
- `lru_cache<Key, Value>(capacity)` 使用哈希表和双向链表。`get` 和 `put` 把条目移到最近使用的位置，`peek` 只读。容量为 0 时 `put` 返回 `false`。插入新键超出容量时淘汰最久未使用的条目。平均操作时间 O(1)，删除、淘汰或清空后不要继续使用相应指针。
- `indexed_heap<Priority>(capacity)` 用 `[0, capacity)` 内的编号定位元素。`set(id, priority)` 可插入或修改优先级，默认较小值先出，相同时编号小的先出。`top` 返回只读指针，修改堆前应取出所需值。`erase` 和 `pop` 为 O(log n)。
- `disjoint_set(n)` 用于维护连通关系，支持 `find`、`unite`、`connected`、`component_size` 和 `components`。按集合大小合并并压缩路径。两项已连通时，`unite` 返回成功，结果值为 `false`。

<a id="range"></a>

## 区间查询

| 数据特征 | 建议结构 | 建立与查询 |
| --- | --- | --- |
| 只读序列或矩形网格 | `prefix_sums::build(values)`、`prefix_grid::build(rows)` | 按元素数线性建立。`sum(l, r)` 或 `sum(top, left, bottom, right)` 为 O(1)，网格各行必须等长 |
| 频繁增加单个数值 | `fenwick(n)` 初始全为 0，或 `fenwick::build(values)` | O(n) 建立，`add(index, delta)` 和 `sum(l, r)` 为 O(log n) |
| 频繁替换单点，支持自定义合并 | `segment_tree(values, identity, combine)` | O(n) 次合并建立，`set(index, value)` 和 `fold(l, r)` 需要 O(log n) 次合并 |
| 固定数据，多次求最小值或最大值 | `sparse_table(values)`，或传入 `std::greater<>{}` 取最大值 | O(n log n) 建表，非空区间 `query(l, r)` 为 O(1) |

前缀和与树状数组使用 `std::int64_t`，计算中间值也要能表示。树状数组会在写入前检查单点和整条更新路径。空区间的和为 0。线段树要求合并满足结合律，单位元在两侧都有效，支持保持顺序的操作。自定义合并的算术边界由调用方处理。

```cpp
#include <cpx/range.hpp>
#include <iostream>

int main() {
    auto stock = cpx::range::fenwick::build({8, 5, 2, 9});
    if (!stock || !stock->add(1, -3)) return 1;
    auto remaining = stock->sum(1, 4);
    if (!remaining) return 1;
    std::cout << *remaining << '\n';  // 13
}
```

`merge_intervals(intervals, merge_touching)` 排序后合并相交区间，忽略空区间，拒绝起点大于终点的输入。默认合并首尾相接的区间，传入 `false` 可保留分界。

<a id="tree"></a>

## 有序集合与祖先查询

`cpx::tree::ordered_set<Key>` 按 AVL 树维护不重复的键。`insert` 和 `erase` 报告集合是否发生变化。`rank(key)` 统计排在该键之前的键数，键不存在时也能查询。`select(k)` 和 `lower_bound(key)` 返回只读指针，找不到时为 `nullptr`。单次操作 O(log n)。

`cpx::tree::ancestor_table::build(parents)` 接受按节点编号排列的父节点数组。唯一根节点指向自身。多根、环、断开的节点和越界编号都会被拒绝。预处理最多使用 O(n log n) 时间和空间，`depth(v)` 为 O(1)，`ancestor(v, steps)`、`lca(a, b)` 和 `distance(a, b)` 为 O(log n)。距离按边数计算。

例如，父节点数组 `{0, 0, 0, 1, 1, 2}` 中，节点 3 和 4 的最近公共祖先是 1，节点 3 到 5 的距离是 4。向上查找 0 步返回节点自身，越过根节点返回 `not_found`。

<a id="graph"></a>

## 图与路径

`cpx::graph::adjacency_list g(n)` 建立有向图。传入第二个参数 `cpx::graph::kind::undirected` 可建立无向图。`add_edge(from, to, weight)` 返回边的插入编号，权重默认为 1。允许重边和自环。无向边的两个方向共用同一个编号。`edges()` 和 `outgoing()` 提供只读访问。

下面的有向图中，0 到 3 的直达代价为 9，经 1 中转的代价为 7。把终点换成孤立节点 2，`path_to` 会返回 `not_found`。

```cpp
#include <cpx/graph.hpp>
#include <iostream>

int main() {
    cpx::graph::adjacency_list g(4);
    if (!g.add_edge(0, 1, 3) || !g.add_edge(1, 3, 4) || !g.add_edge(0, 3, 9))
        return 1;
    auto paths = cpx::graph::dijkstra(g, 0);
    if (!paths) return 1;
    auto route = paths->path_to(3);
    if (!route) return 2;
    std::cout << *paths->distance[3] << '\n';
    for (auto id : *route) std::cout << id << ' ';  // 0 1 3
}
```

记 V 为顶点数，E 为边数。遍历和强连通分量使用显式队列或栈，可处理较深的图。

| 接口 | 输入与结果 | 时间 |
| --- | --- | --- |
| `bfs(g, start)`、`dfs(g, start)` | 按邻边插入顺序访问可达顶点，返回顶点序列 | O(V + E) |
| `topological_sort(g)` | 仅用于有向图。多个顶点同时就绪时先取编号最小的，有环返回 `invalid_data` | O(E + V log V) |
| `strongly_connected_components(g)` | 返回分量数 `count` 和每个顶点的 `label`，无向图得到普通连通分量 | O(V + E) |
| `dijkstra(g, source)` | 要求全图边权非负，用索引堆更新优先级 | O((V + E) log(V + 1)) |
| `bellman_ford(g, source)` | 允许负边。存在可达负环时返回 `invalid_data`，若中间距离先下溢则返回 `too_large` | 最多 V 轮，每轮 O(V + E) |
| `kruskal(g)` | 仅用于无向图。返回森林总权重 `weight`、分量数 `components` 和选中的 `edge_ids` | O(V + E log(E + 1)) |
| `max_flow(g, source, sink)` | 仅用于有向图，边权表示非负容量，起终点必须不同。返回总流量 `value`、各边流量 `edge_flow` 和最小割源侧标记 `source_side` | Edmonds–Karp，每次增广使用一次广度优先搜索 |

两种最短路都用 `std::optional<std::int64_t>` 保存距离，无法到达的顶点没有距离。`path_to` 返回包含起点和终点的顶点序列。最大流把正向和反向的剩余容量分别存放，重边和方向相反的原始边各自保留流量，原图可重复使用。

<a id="match"></a>

## 文本检索

`match` 按字节处理 `std::string_view`，支持内嵌零字节。中文 UTF-8 文本的偏移量可以直接传给 `substr`。最长回文也按字节比较，不能用它判断汉字序列是否回文。

```cpp
#include <cpx/match.hpp>
#include <iostream>

int main() {
    auto words = cpx::match::multi_pattern::build({"算法", "法"});
    if (!words) return 1;
    auto hits = words->search("算法和算法", 100);
    if (!hits) return 1;
    for (auto h : *hits)
        std::cout << h.pattern << ' ' << h.offset << '\n';
}
```

- `find_all(text, pattern, limit)` 使用 KMP，返回全部重叠命中的起始字节下标。`prefix_table(pattern)` 给出每个前缀的最长相同真前后缀长度。单次搜索用时 O(文本长度 + 模式长度)。
- `multi_pattern::build(patterns)` 构建可复用的 Aho–Corasick 自动机。`search(text, limit)` 返回模式编号和偏移。按结束位置从前到后输出，同一位置先输出较长的模式，再输出其后缀。重复模式保留各自的编号。上例输出的偏移依次为 0、3、9 和 12。
- 两种搜索都拒绝空模式。默认最多返回 1,000,000 项，超限返回 `too_large`，不会把截断结果当作完整结果。可重复使用自动机检索多段文本。
- `z_values(text)` 给出各后缀与原串的公共前缀长度，非空时第 0 项为全文长度。`longest_palindrome(text)` 使用 Manacher 算法，返回最靠左的最长回文的 `start` 和 `length`。二者均为线性时间。
- `trie` 按完整键去重，提供 `insert`、`erase`、`contains` 和 `prefix_count`。`suggest(prefix, limit)` 按无符号字节的字典序返回补全结果，默认最多 10 项。空前缀可以查询整个词典。

<a id="dp"></a>

## 动态规划

先看排期。任务 0 与任务 1 重叠，任务 2 结束时正好可以开始任务 0。下面选择任务 2、0、3，得到总收益 10。

```cpp
#include <cpx/dp.hpp>
#include <iostream>

int main() {
    auto plan = cpx::dp::weighted_schedule({
        {2, 3, 6}, {1, 3, 8}, {0, 2, 3}, {3, 6, 1}
    });
    if (!plan) return 1;
    std::cout << plan->value << '\n';
    for (auto i : plan->indices) std::cout << i << ' ';
}
```

| 接口 | 返回内容 | 时间 |
| --- | --- | --- |
| `longest_increasing_subsequence(data)` | 一条严格递增子序列的原始下标，可传比较器 | O(n log n) |
| `max_subarray(data)` | 和最大的非空连续区间 `[start, end)` 及 `sum`。全负时也会选一个元素 | O(n) |
| `edit_distance(a, b)` | 插入、删除、替换的最小总次数，三者代价均为 1。额外空间 O(min(n, m)) | O(nm) |
| `lcs(a, b)` | 一条最长公共子序列。用一行长度和每格一个方向位恢复序列 | O(nm) |
| `knapsack(items, capacity)` | 0/1 背包，每件为 `{weight, value}`。允许零重量，每件至多选择一次。返回 `value` 和 `indices` | O(n × (capacity + 1)) |
| `min_coins(coins, target)` | 可重复使用正面额。返回数量最少的一组面额，无解返回 `not_found` | O(面额数 × target) |
| `weighted_schedule(jobs)` | 每项为 `{start, end, value}`，要求 start 小于 end。返回最大收益和按时间排列的原始下标 | O(n log n) |

编辑距离和最长公共子序列的 `std::string_view` 重载按字节计算。中文可用 `std::u32string_view` 重载按码点处理，例如 `edit_distance(U"算法库", U"算法")` 得到 1。库不做 Unicode 规范化。

上表中的编辑距离、最长公共子序列、背包和找零接口可在末尾传入计算规模上限。默认 16,000,000，分别检查两个串的长度乘积、物品数 × (容量 + 1)、面额数乘以目标金额。这个数字不表示字节数。背包与排期允许不选任何项，收益相同时保留之前的方案。

<a id="number"></a>

## 整数与数论

- `checked_add`、`checked_sub`、`checked_mul` 接受两个 `std::int64_t`。其余数论运算使用无符号整数。`lcm` 和 `binomial(n, k)` 分别求最小公倍数与组合数，放不进 64 位时返回 `too_large`。`k > n` 为参数错误。
- `mul_mod(a, b, m)` 和 `pow_mod(a, exponent, m)` 要求 m 大于 0。`inverse_mod(a, m)` 要求 m 至少为 2，没有逆元时返回 `not_found`。
- `combine({r1, m1}, {r2, m2})` 合并两个同余条件，模数可不互质。例如 `combine({2, 6}, {5, 9})` 得到余数 14、模数 18。条件不相容时返回 `not_found`。
- `is_prime(n)` 在 64 位无符号范围内使用前 12 个素数作 Miller–Rabin 检验的底数。适用范围见 [Sorenson 与 Webster 的定理 1.1](https://arxiv.org/pdf/1509.00864#page=2)。
- `primes_up_to(n, budget)` 列出不大于 n 的素数，默认上限为 10,000,000。`factorize(n, trial_limit)` 对正整数返回 `{prime, exponent}` 列表，1 对应空列表。默认最多试除到 1,000,000。剩余部分仍为合数且还需继续试除时返回 `too_large`，不会把未分解的合数报告为素因子。

<a id="geometry"></a>

## 平面几何

`cpx::geometry::point` 用两个 `std::int32_t` 表示平面直角坐标。方向、点在线段上、相交和点在多边形中的判断都用整数计算，支持坐标的完整取值范围。

```cpp
#include <cpx/geometry.hpp>
#include <iostream>

int main() {
    namespace geo = cpx::geometry;
    auto hull = geo::convex_hull({{0, 0}, {4, 0}, {1, 1}, {4, 3}, {0, 3}});
    auto where = geo::point_in_polygon(hull, {1, 1});
    if (!where || *where != geo::location::inside) return 1;
    std::cout << geo::polygon_area(hull) << '\n';  // 12
}
```

- `orientation(a, b, c)` 逆时针返回 1，顺时针返回 −1，共线返回 0。`on_segment(a, b, p)` 与 `segments_intersect(a, b, c, d)` 都包含端点，重叠和退化为点的线段也能判断。`distance(a, b)` 返回浮点欧氏距离。
- `convex_hull(points)` 用 O(n log n) 时间构建凸包，去掉重复点和边上多余的共线点。从字典序最小的点开始逆时针排列，结尾不重复首点。全部共线时最多保留两个端点。
- `point_in_polygon(polygon, p)` 至少需要三个顶点。按奇偶规则区分 `inside`、`boundary` 和 `outside`。`polygon_area` 对顶点序列的有向面积取绝对值，少于三个点时返回 0。对自交轮廓，各部分的有向面积可能抵消。两个接口均为 O(n)。

<a id="stats"></a>

## 描述统计与线性拟合

对连续到达的读数，可逐项调用 `moments::add`，也可以把每批数据交给 `summarize` 后合并。每次更新和合并只需常量时间和空间。

```cpp
#include <cpx/stats.hpp>
#include <iostream>

int main() {
    auto first = cpx::stats::summarize({3, 5});
    auto second = cpx::stats::summarize({1, 7});
    if (!first || !second || !first->merge(*second)) return 1;
    auto mean = first->mean();
    auto variance = first->variance();
    if (!mean || !variance) return 1;
    std::cout << *mean << ' ' << *variance << '\n';  // 4 5
}
```

- `count`、`minimum`、`maximum`、`mean`、`variance` 和 `standard_deviation` 读取累计结果。默认计算总体方差或总体标准差。传入 `variance_type::sample` 则使用 n − 1 作为分母。空数据没有极值或均值，样本方差至少需要两项。更新和合并失败时保留先前状态。
- `quantile(data, p)` 对 0 到 1 之间的 p，在排序后下标 p × (n − 1) 两侧线性插值。`median(data)` 对应 p = 0.5。选择过程平均用时 O(n)，不会修改原数组。
- `moving_average(data, width)` 以 O(n) 时间返回所有完整窗口的均值，宽度必须介于 1 和 n 之间。
- `fit_line(x, y)` 用最小二乘法拟合直线，返回 `slope`、`intercept` 和 `predict(x)`。两组数据需等长且至少有两对观测值。横坐标都相同时返回 `invalid_data`。接口使用 `double`，存在浮点舍入误差。统计输入拒绝 NaN 和无穷值。

## 接入外部工程

已有 C++17 工程也可以直接使用本地交付的 `cpx-algorithms-0.6.0-headers.zip`。解压后将 `include/` 加入头文件搜索路径，包含 `<cpx/algorithms.hpp>` 或所需的单个头文件。该包带有 `cpx/result.hpp` 和全部子库的头文件。名称以 `-r1.zip` 结尾的源码归档仅包含各自配方的文件，依赖由 cpx 安装。

使用 cpx 管理依赖时，先执行 `cpx venv --frozen` 创建[项目环境](../docs/environments.md#external-cmake)。CMake 可按需使用整包或子库。下列配置以当前目录的 `main.cpp` 为入口。

```cmake
cmake_minimum_required(VERSION 3.16)
project(example LANGUAGES CXX)
find_package(cpx_algorithms CONFIG REQUIRED)
add_executable(example main.cpp)
target_compile_features(example PRIVATE cxx_std_17)
target_link_libraries(example PRIVATE cpx_algorithms::algorithms)
```

只用图算法时，改用 `find_package(cpx_graph CONFIG REQUIRED)` 和 `cpx_graph::graph`。各子库的导出名见[配方目录](README.md#packages)。使用 pkg-config 时，可运行 `cpx exec -- pkg-config --cflags --libs --static cpx-algorithms`。

外部项目若动态链接 Windows 的 LLVM-MinGW 运行库，在项目目录通过 `cpx exec -- .\build\example.exe` 启动，便可使用环境中提供的 DLL。通过 cpx 自己构建并分发应用时，使用 `cpx build --release --bundle --sbom` 并保留整个分发目录。
