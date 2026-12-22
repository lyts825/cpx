# 实用算法与数据结构

[配方与平台](README.md#packages) · [基础算法](ALGORITHMS.md) · [扩展算法](ADVANCED.md) · [命令行示例](../examples/algolab/README.md)

## 安装与升级

本页介绍 `cpx/algorithms 0.3.0` 新增的 13 个实用算法库。当前整包 0.6.0 还包含[优化算法](OPTIMIZE.md)和[自动求导](AUTODIFF.md)，共 35 个 C++17 头文件库。三个原生目标和两种 Wasm 目标使用同一套接口。

在工程目录运行 `cpx add cpx/algorithms --offline`，然后包含 `<cpx/algorithms.hpp>`。只要排期和空档查询时，运行 `cpx add cpx/schedule cpx/rangeset --offline`，分别包含 `<cpx/schedule.hpp>` 和 `<cpx/rangeset.hpp>`。本页每段 C++ 代码都能单独编译运行。

已有工程可保留旧锁。`^0.1.0`、`^0.2.0` 和 `^0.3.0` 分别选择包含 10、20 和 33 个子库的整包。`^0.4.0` 和 `^0.5.0` 选择的整包分别包含 `optimize` 0.1.0 和 0.2.0。要让投影梯度法和 Adam 自动求导，请将清单中直接依赖 `optimize` 的条目改为 `^0.3.0`。通过整包使用时，请将 `cpx.toml` 的 `[dependencies]` 中的整包约束改为

```toml
algorithms = { registry = "cpx", version = "^0.6.0" }
```

然后运行 `cpx lock --offline` 和 `cpx build --frozen`。已有的 CMake 工程可链接 `cpx_algorithms::algorithms`，pkg-config 模块名为 `cpx-algorithms`。单库导出名见[包清单](README.md#packages)。独立头文件包 `cpx-algorithms-0.6.0-headers.zip` 已带齐依赖，解压后将 `include/` 加入头文件搜索路径即可。

## 按任务选库

| 任务 | 子库 | 主要接口 |
| --- | --- | --- |
| 移动清单中的连续条目、反转选区 | [`sequence`](#sequence) | `indexed_sequence` |
| 合并占用时段、找连续空档 | [`rangeset`](#rangeset) | `interval_set` |
| 按频次淘汰、按到期时间清理 | [`cache`](#cache) | `lfu`、`expiring_lru` |
| 大额正负数相抵、重复查询区间和 | [`totals`](#totals) | `accumulator`、`prefix_table` |
| 覆盖指定条目、找最短达标区间 | [`window`](#window) | `minimum_cover`、`shortest_sum_at_least` |
| 合并排序结果、按键关联两张表 | [`merge`](#merge) | `k_way`、`inner_join`、`optimal_plan` |
| 对比两版内容、应用或撤销变更 | [`diff`](#diff) | `between`、`apply`、`invert` |
| 更新二维数据、寻找全为 1 的最大区域 | [`matrix`](#matrix) | `fenwick_grid`、`largest_rectangle`、`largest_square` |
| 找最近的服务点、批量查询两点距离 | [`paths`](#paths) | `multi_source`、`dag_longest`、`all_pairs` |
| 汇总子树或树上路径、寻找树的重心 | [`forest`](#forest) | `heavy_light` |
| 分配会议室、求工期和关键路径 | [`schedule`](#schedule) | `assign_rooms`、`select_activities`、`critical_path` |
| 检查互斥关系、布尔条件和差值上限 | [`constraints`](#constraints) | `parity_set`、`two_sat`、`differences` |
| 回放连接变更、查询当时的分组 | [`timeline`](#timeline) | `evaluate` |

下标从 0 开始，区间 `[first, last)` 包含左端、不含右端。对 `cpx::result<T>` 先判断调用是否成功，再取 `*r` 或 `r->`。对 `result<bool>`，`if (r)` 表示调用成功，布尔答案是 `*r`。失败时读 `r.error().code`。

- `invalid_argument` 表示参数越界、区间颠倒或输入格式错误。
- `invalid_data` 表示输入结构不满足算法要求，例如依赖成环。
- `not_found` 表示无解、不可达或缺少所需信息。
- `too_large` 表示超过数值范围或工作量上限。下文的限额分别按单元格、下标对或边记录计数。仍需按可用内存限制输入，尤其在 Wasm 中。

<a id="sequence"></a>

## 调整清单顺序

`splice(first, last, dest)` 先剪下选区，再按**剪下后的序列**确定插入位置。例如从 `A B C D` 剪下 `B C`，剩下 `A D`，位置 2 就在 `D` 后面。

```cpp
#include <cpx/sequence.hpp>
#include <iostream>

int main() {
    cpx::sequence::indexed_sequence<char> items({'A', 'B', 'C', 'D'});
    if (!items.splice(1, 3, 2) || !items.reverse(2, 4)) return 1;
    items.for_each([](char c) { std::cout << c; });
    std::cout << '\n';  // ADCB
}
```

`indexed_sequence<T>` 用子树大小定位元素，用 AVL 树保持平衡。用 `std::vector` 建树、`for_each` 遍历和 `values()` 导出副本均用时 O(n)。`at(i)` 返回只读指针，越界返回 `nullptr`。`insert(pos, value)` 在指定位置前插入，`erase(pos)` 返回移走的元素。

`split_off(pos)` 保留前缀并返回后缀，`append(std::move(other))` 接管另一棵树并清空它，不能追加自身。定位、插入、删除、反转、移动、拆分与拼接均用时 O(log n)。序列只能移动，元素可以是仅支持移动的类型，此时用 `for_each` 读取，避免调用需要复制元素的 `values()`。

<a id="rangeset"></a>

## 查找连续空档

`interval_set` 把重叠或首尾相接的区间合并成一段。下面在 `[0, 20)` 内寻找最早能连续使用 3 个时间单位的空档。

```cpp
#include <cpx/rangeset.hpp>
#include <iostream>

int main() {
    cpx::rangeset::interval_set busy;
    if (!busy.add(0, 4) || !busy.add(6, 9) || !busy.add(12, 15)) return 1;
    auto start = busy.first_gap(0, 20, 3);
    if (!start) return 1;
    std::cout << busy.covered() << ' ' << *start << '\n';  // 10 9
}
```

- `add(l, r)` 和 `remove(l, r)` 分别返回新增、移除的覆盖长度。集合不记录重叠次数，移除时直接扣掉相交部分。端点为有符号 64 位数，长度为无符号 64 位数。
- `contains(x)` 检查一个点，`covers(l, r)` 检查整段。空区间始终被覆盖。`gaps(l, r)` 返回范围内的所有空档，`first_gap` 要求宽度为正，找不到时返回 `not_found`。
- `segments()` 提供按起点排序的只读视图。`intersection(other)` 求交集，`difference(other)` 求差集。若有 m 段，查点用时 O(log m)，增删和空档查询另加遍历到的段数，`covered()` 扫描全部 m 段。

<a id="cache"></a>

## 控制缓存容量和有效期

`lfu` 优先淘汰命中次数最少的键，次数相同时淘汰最久未使用的键。`expiring_lru` 同时考虑最近访问和到期时间，由调用方明确推进时钟。

```cpp
#include <cpx/cache.hpp>
#include <iostream>

int main() {
    cpx::cache::lfu<int, int> hot(2);
    hot.put(1, 10);
    hot.put(2, 20);
    if (!hot.get(1) || !hot.put(3, 30)) return 1;
    cpx::cache::expiring_lru<int, int> session(2);
    auto saved = session.put(7, 42, 5);
    if (!saved || !*saved || !session.advance_to(4) || !session.get(7)) return 1;
    auto expired = session.advance_to(5);
    if (!expired) return 1;
    std::cout << hot.frequency(1) << ' ' << hot.frequency(2)
              << ' ' << *expired << '\n';  // 2 0 1
}
```

两个缓存都提供 `get`、`peek`、`erase` 和 `resize`。读取未命中返回 `nullptr`，`peek` 不改变使用记录。返回的指针由缓存持有，删除、替换、淘汰或过期后应重新查询。容量为 0 时不保存条目。

- `lfu` 的新条目频次为 1，命中或覆盖写入时加 1，达到无符号 64 位上限后保持不变。哈希查找、更新和淘汰的平均时间都是 O(1)。
- `expiring_lru` 从时刻 0 开始。`advance_to(t)` 要求时间不倒退，返回到期时刻小于等于 t 的清理条数。`put(key, value, ttl)` 从当前时刻计算期限，读取不续期。`ttl` 为 0 会移除旧条目并成功返回 `false`。期限溢出时保留旧条目。每个键只保留一个计时记录，写入用时 O(log n)。

<a id="totals"></a>

## 求和时保留进位

`totals` 用两个 64 位无符号整数保存 128 位有符号中间值。下面前两项相加超出 64 位有符号范围，三项总和却能准确表示。

```cpp
#include <cpx/totals.hpp>
#include <cstdint>
#include <iostream>
#include <limits>

int main() {
    constexpr auto hi = (std::numeric_limits<std::int64_t>::max)();
    cpx::totals::prefix_table amounts({hi, 5, -hi});
    auto total = amounts.sum(0, 3);
    if (!total) return 1;
    std::cout << *total << '\n';  // 5
}
```

一次求和用 `cpx::totals::sum(values)`。多次区间查询用 `prefix_table`，建表用时 O(n)，单次查询用时 O(1)。查询 `amounts.sum(0, 2)` 返回 `too_large`。流式输入用 `accumulator`，其 `add`、`subtract` 可接收 64 位有符号数或另一个累加器。超出 128 位范围时原值不变，`value()` 负责检查结果能否转回 64 位。

<a id="window"></a>

## 找到最短达标区间

`shortest_sum_at_least` 支持正数、零和负数。它用单调队列维护前缀和，在线性时间内找到和至少为阈值的最短非空区间。下例选中 `2, 7`。

```cpp
#include <cpx/window.hpp>
#include <iostream>

int main() {
    auto span = cpx::window::shortest_sum_at_least({2, -3, 4, 2, 7}, 8);
    if (!span) return 1;
    std::cout << span->first << ' ' << span->last << '\n';  // 3 5
}
```

以下接口按值统计频次，元素须支持哈希和相等比较。它们的平均用时与输入总长度成正比。多个最优区间等长时均取最靠左的一段。

- `distinct_counts(values, width)` 逐窗返回不同值的个数，宽度须在 1 到序列长度之间。
- `longest_at_most(values, k)` 直接返回不同值至多 k 种的最长区间。k 为 0 时得到空区间。
- `minimum_cover(values, required)` 要求覆盖每个给定值及其出现次数。空需求返回 `[0, 0)`。最短覆盖和最短达标区间找不到时均返回 `not_found`。

<a id="merge"></a>

## 合并有序记录

`k_way` 返回每条记录的来源 `{run, index}`，可用来访问原表的其他列。相同键先按输入表编号排序，再保留表内顺序。

```cpp
#include <cpx/merge.hpp>
#include <iostream>
#include <vector>

int main() {
    std::vector<std::vector<int>> runs{{1, 4}, {1, 2}};
    auto order = cpx::merge::k_way(runs);
    auto matches = cpx::merge::inner_join(runs[0], runs[1]);
    if (!order || !matches) return 1;
    for (auto p : *order) std::cout << runs[p.run][p.index];
    std::cout << ' ' << matches->size() << '\n';  // 1124 1
}
```

- 合并 k 张表、共 n 条记录时，`k_way` 用小根堆维护各表的下一条记录，用时 O(k + n log(k + 1))。`inner_join(left, right, limit)` 按相等的键输出左右表的行号对。若某键两边各有 a 和 b 行，就会产生 a × b 对。默认总上限为 1,000,000 对，超过上限返回 `too_large`，不返回截断结果。
- 两个接口的末个参数都可传入严格弱序比较器，默认按升序比较。任一输入表未按该顺序排列时返回 `invalid_argument`。
- 若每次只能合并两个文件，且成本等于两个文件的大小之和，`optimal_plan({2, 3, 7})` 会先合并 2 和 3，总成本 `cost` 为 17。每步 `steps[i]` 记录两个输入编号和合并后的大小，输出编号为 n + i。大小和总成本都用 64 位无符号数表示。

<a id="diff"></a>

## 生成和撤销编辑记录

`between` 生成由保留、删除和插入组成的编辑脚本，使删除和插入的元素总数最少。下面把“旧”替换成“新”，再反向应用脚本恢复原文。

```cpp
#include <cpx/diff.hpp>
#include <iostream>
#include <string>

int main() {
    std::u32string before = U"旧版本", after = U"新版本";
    auto edits = cpx::diff::between(before, after);
    if (!edits) return 1;
    auto updated = cpx::diff::apply(before, *edits);
    if (!updated || *updated != after) return 1;
    auto restored = cpx::diff::apply(*updated, cpx::diff::invert(*edits));
    if (!restored) return 1;
    std::cout << (*restored == before) << '\n';  // 1
}
```

`std::string_view` 按字节比较，`std::u32string_view` 按码点比较。要按行或按词处理，可传两个 `std::vector<T>`。每个片段的 `op` 是 `keep`、`erase` 或 `insert`，`data` 是对应内容。`apply` 核对所有保留、删除的内容以及原文是否恰好用完，不匹配则返回 `invalid_data`。

算法先去掉公共前后缀。设剩余两段长度为 m 和 n，默认要求 m × n 不超过 16,000,000，可用第三个参数更改上限。Hirschberg 算法按第一段递归拆分，使用长度与第二段成正比的滚动数组。除输入输出外还需对数深度的递归栈。

<a id="matrix"></a>

## 查询二维区域

`fenwick_grid` 适合反复改单格、查矩形总量。`largest_rectangle` 和 `largest_square` 从布尔矩阵中寻找全部为真的最大矩形和正方形。

```cpp
#include <cpx/matrix.hpp>
#include <iostream>

int main() {
    auto grid = cpx::matrix::fenwick_grid::build(2, 3);
    if (!grid || !grid->add(0, 1, 6) || !grid->add(1, 2, -2)) return 1;
    auto total = grid->sum(0, 1, 2, 3);
    cpx::matrix::mask cells{{0, 1, 1}, {1, 1, 1}};
    auto box = cpx::matrix::largest_rectangle(cells);
    if (!total || !box) return 1;
    std::cout << *total << ' ' << box->area() << '\n';  // 4 4
}
```

- `build(rows, columns, max_cells)` 创建初始值全为 0 的二维树状数组。行列数均须为正，默认最多 4,000,000 格。`add(row, column, delta)` 先检查单格和所有受影响的区块，任一值超出有符号 64 位范围就拒绝整次修改。`sum(top, left, bottom, right)` 按行、列各取一个左闭右开区间，用宽整数计算后再检查最终结果。两种操作均用时 O(log R × log C)，R、C 为行列数。
- 布尔矩阵要求各行等长。结果含 `top`、`left`、`bottom`、`right`，用 `area()` 取面积。面积相同时选这四项组成的字典序最小的矩形。无有效区域时四项均为 0。两个算法均用时 O(R × C)，额外空间 O(C)。
- 单独处理直方图用 `largest_histogram(heights)`。结果含区间 `[first, last)`、`height` 和 `area`。面积相同时先选更高的矩形，再选更靠左的。单调栈使各柱最多进出栈一次。

<a id="paths"></a>

## 查找最近服务点和两点路线

沿用 [`graph::adjacency_list`](ALGORITHMS.md#graph)。两个服务点到顶点 2 的成本相同，`multi_source` 会选择编号较小的服务点 0。

```cpp
#include <cpx/paths.hpp>
#include <iostream>

int main() {
    cpx::graph::adjacency_list roads(4);
    if (!roads.add_edge(0, 2, 3) || !roads.add_edge(1, 2, 3) ||
        !roads.add_edge(2, 3, 2)) return 1;
    auto near = cpx::paths::multi_source(roads, {1, 0});
    if (!near || !near->owner[3] || !near->distance[3]) return 1;
    std::cout << *near->owner[3] << ' ' << *near->distance[3] << '\n';  // 0 5
}
```

- `multi_source` 从至少一个起点出发，要求所有边权非负。多源 Dijkstra 以距离和起点编号共同确定优先级，包括有零权边的情形。不可达点的 `owner` 和 `distance` 均为空。`path_to(v)` 给出从所属起点到 v 的顶点序列。
- `dag_shortest(g, s)` 和 `dag_longest(g, s)` 按拓扑序求单源最短路或最长路，可含负权边，图必须有向且无环。时间 O(V + E)。这两个接口和多源接口在任一可达点的最优距离超出有符号 64 位时返回 `too_large`。
- `all_pairs::build(g, max_vertices)` 用 Floyd–Warshall 算法预处理，默认最多 512 个顶点，时间 O(V³)，空间 O(V²)。`distance(a, b)` 用时 O(1)，`path(a, b)` 的用时与路线长度成正比。不可达返回 `not_found`，从 a 能经过负环再到 b 时返回 `invalid_data`，距离超出 64 位表示范围时返回 `too_large`。其他点对仍可查询。

<a id="forest"></a>

## 把树上路径拆成区间

`heavy_light` 对无向森林做重链剖分。下例按路径方向读取顶点，依次输出 2、1、3。

```cpp
#include <cpx/forest.hpp>
#include <iostream>

int main() {
    cpx::graph::adjacency_list tree(4, cpx::graph::kind::undirected);
    if (!tree.add_edge(0, 1) || !tree.add_edge(1, 2) || !tree.add_edge(1, 3)) return 1;
    auto index = cpx::forest::heavy_light::build(tree);
    if (!index) return 1;
    auto path = index->path(2, 3);
    if (!path) return 1;
    for (auto part : *path) {
        for (auto i = part.first; i < part.last; ++i) {
            auto pos = part.reversed ? part.last - 1 - (i - part.first) : i;
            std::cout << index->order()[pos] << '\n';
        }
    }
}
```

`build(g, roots)` 对每棵树最多指定一个根，默认选该树中编号最小的顶点。它拒绝自环、平行边和其他环路。建表用时 O(V + E)，遍历不依赖递归。`root(v)`、`parent(v)`、`position(v)` 和 `subtree(v)` 均为常数时间。根的父节点为自身。

- `lca(a, b)` 和 `path(a, b)` 用时 O(log V)，跨树查询返回 `not_found`。`subtree` 和 `path` 返回的区间都指向 `order()`。求和不受方向影响，可将权重按这个顺序交给 [`totals::prefix_table`](#totals) 做区间查询。若要按路线读取顶点，应依次处理各段，遇到 `reversed` 为真时倒序读取该段。
- 若把父边的权重存在子节点的位置，调用 `path(a, b, true)` 可跳过最近公共祖先，只取路径上的边。
- `centroids()` 按顶点编号列出各树的重心。`distance_sums()` 计算每个顶点到同一棵树内所有点的距离之和，按边数计，不使用边权。这两个操作各用时 O(V)。

<a id="schedule"></a>

## 分配会议室和计算工期

会议按非空的 `[start, end)` 计时，一场结束时下一场就能入场。任务排期则使用时长和依赖关系，允许互不依赖的任务并行执行。

```cpp
#include <cpx/schedule.hpp>
#include <iostream>

int main() {
    auto rooms = cpx::schedule::assign_rooms({{1, 4}, {2, 5}, {4, 7}, {7, 9}});
    auto plan = cpx::schedule::critical_path({3, 2, 5, 1}, {{0, 2}, {1, 2}, {2, 3, 2}});
    if (!rooms || !plan) return 1;
    std::cout << rooms->count << ' ' << plan->finish << ' ' << plan->slack[1]
              << '\n';  // 2 11 1
}
```

- `assign_rooms` 使用最少的房间数 `count`，在 `room[i]` 中给出输入第 i 场会议的房间编号。每次优先复用编号最小的空闲房间。只有一间房、想保留尽可能多的会议时用 `select_activities`，返回按结束时间排列的原始下标。这两个算法都用时 O(n log n)。
- `critical_path(duration, dependencies)` 假设资源充足，所有任务最早从时刻 0 开始。`{before, after, lag}` 表示前一任务结束后至少等待 `lag` 才能启动后一任务，省略时为 0。时长和等待时间都不能为负。
- `finish` 为最早完工时间，`chain` 为一条关键路径。`earliest`、`latest` 分别给出任务最早和最晚的开工时刻，差值 `slack` 为可推迟的时间。上例的关键路径为 0 → 2 → 3，任务 1 可推迟 1 个时间单位。依赖成环时返回 `invalid_data`。计算用时 O(V + E)。

<a id="constraints"></a>

## 检查分组条件和差值上限

`parity_set` 适合边录入边检查“同组或异组”条件。`two_sat` 一次求解由多个“或”条件组成的布尔问题。`differences` 处理两个变量之间的差值上限。

```cpp
#include <cpx/constraints.hpp>
#include <iostream>

int main() {
    using namespace cpx::constraints;
    parity_set groups(3);
    if (!groups.require(0, 1, true) || !groups.require(1, 2, true)) return 1;
    auto apart = groups.different(0, 2);
    auto choice = two_sat(2, {{{0, true}, {0, true}}, {{0, false}, {1, true}}});
    if (!apart || !choice) return 1;
    std::cout << *apart << ' ' << (*choice)[0] << ' ' << (*choice)[1] << '\n';  // 0 1 1
}
```

- `require(a, b, different)` 用带奇偶关系的并查集维护约束。成功时 `true` 表示合并，`false` 表示已有条件可推出该关系。冲突返回 `invalid_data` 并保留原状态。`different(a, b)` 无法推断时返回 `not_found`。按大小合并使单次操作的最坏用时为 O(log n)。
- `two_sat(n, clauses)` 中，`{i, true}` 表示变量 i 为真，`{i, false}` 表示为假。每个子句包含两项，至少满足一项，重复同一项即可强制取值。算法在蕴含图上求强连通分量，用时 O(n + m)，m 是子句数。
- `differences(n, rules)` 的 `{from, to, maximum}` 表示 `x[to] - x[from] <= maximum`。例如 `{1, 0, -3}` 要求变量 1 至少比变量 0 大 3。算法用宽整数进行 Bellman–Ford 松弛，最多扫描 n 轮。必要时整体平移以使答案落入有符号 64 位范围，仍无法表示则返回 `too_large`。布尔条件或差值条件无解均返回 `not_found`。

<a id="timeline"></a>

## 回放网络连接变化

`evaluate` 接收完整的无向边变更记录和查询序列。它只回答查询，保留每条查询在原始事件列表中的下标 `index`。下面先接通三个顶点，再断开 0 和 1，最后查询 0 与 2 是否连通。

```cpp
#include <cpx/timeline.hpp>
#include <iostream>

int main() {
    using namespace cpx::timeline;
    auto answers = evaluate(4, {
        {action::add, 0, 1}, {action::add, 1, 2}, {action::component_size, 0},
        {action::components}, {action::remove, 1, 0}, {action::connected, 0, 2}
    });
    if (!answers) return 1;
    for (auto answer : *answers)
        std::cout << answer.index << '=' << answer.value << '\n';
}
```

输出依次为 `2=3`、`3=2`、`5=0`。`component_size` 统计指定顶点所在组的顶点数，`components` 统计组数，孤立点也算一组。`connected` 用 1 表示连通，0 表示不连通。

同一条边可以重复加入，反向删除等效，最后一份移除后才断开。删除不存在的边返回 `invalid_data`。算法只为查询时刻建线段树，把边的生效区间分解后用可回滚并查集处理。第三个参数 `max_entries` 默认限制树中存储的边记录总数为 4,000,000。一条边可能占用多条记录。只有新增和在线查询时，可直接使用 [`ds` 的并查集](ALGORITHMS.md#ds)。
