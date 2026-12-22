# 扩展算法与数据结构

[配方与平台](README.md#packages) · [Wasm 限制](README.md#wasm-limits) · [应用库和示例](../README.md#libraries)

本页介绍随 `cpx/algorithms 0.2.0` 加入的 10 个子库。整包 0.6.0 同时包含这些库、[10 个基础库](ALGORITHMS.md)、[13 个实用库](PRACTICAL.md)、[优化算法库](OPTIMIZE.md)和[自动求导库](AUTODIFF.md)。在工程目录运行以下命令，然后包含 `<cpx/algorithms.hpp>`。

```sh
cpx add cpx/algorithms --offline
```

如只需要滚动中位数和任务分配，执行 `cpx add cpx/collections cpx/assignment --offline`。各子库的版本都是 0.1.0，使用 C++17。原生和两种 Wasm 目标均可用。可用 [algokit](../examples/algokit/README.md) 直接试用五个扩展命令。

**升级已有工程**

整包 0.1.0、0.2.0 和 0.3.0 分别提供 10、20 和 33 个子库。0.4.0 加入第 34 个子库 `optimize`，0.5.0 将它升级至 0.2.0。0.6.0 加入第 35 个子库 `autodiff`，并将 `optimize` 升级至 0.3.0。要使用最新整包，请在 `cpx.toml` 的 `[dependencies]` 下把原有条目改成下面这一行。若清单还直接依赖 `optimize`，将其约束同步改为 `^0.3.0`。执行 `cpx lock --offline` 更新锁文件，再用 `cpx build --frozen` 构建。

```toml
algorithms = { registry = "cpx", version = "^0.6.0" }
```

## 如何选库

| 要解决的问题 | 子库 | 主要接口 |
| --- | --- | --- |
| 滑动窗口中位数、撤销一组操作 | [`collections`](#collections) | `median_set`、`rollback_dsu` |
| 批量标记状态、判断能否凑出目标值 | [`bits`](#bits) | `dynamic_bitset`、`subset_sum`、`xor_basis` |
| 批量更新区间、查询子区间分位数、保留历史版本 | [`interval`](#interval) | `lazy_tree`、`wavelet_matrix`、`persistent_array` |
| 找出断开后影响连通性的节点和边、遍历全部边 | [`connectivity`](#connectivity) | `cut_vertices_and_bridges`、`euler_trail` |
| 给人员分配任务、最小化总成本 | [`assignment`](#assignment) | `maximum_matching`、`minimum_cost` |
| 对一份文本反复查词、查找最长重复片段 | [`suffix`](#suffix) | `index`、`longest_common_substring` |
| 找最近的点和矩形内的点 | [`spatial`](#spatial) | `kd_tree`、`closest_pair` |
| 划分区域、计算步数、按成本规划路线 | [`grid`](#grid) | `cost_map` |
| 按序号取组合或排列、逐项生成方案 | [`combinatorics`](#combinatorics) | `combination_at`、`permutation_rank` |
| 数据量持续增长时估计频次、取样 | [`stream`](#stream) | `bloom_filter`、`count_min_sketch`、`heavy_hitters`、`reservoir` |

下标从 0 开始，序列区间采用 `[l, r)`。先判断 `cpx::result<T>` 是否成功，再用 `*r` 读取值。`result<bool>` 中的 `false` 可以表示“无匹配”或“未发生更改”。失败时用 `r.error().code` 区分参数无效、无解和超限，详见[错误处理约定](ALGORITHMS.md)。

下文的复杂度把单次元素复制、比较或合并视为常数操作。容器需要为实际数据分配内存。尤其在 Wasm 上，构建区间索引、后缀索引或大型网格前应限制输入规模。分配失败遵循所在 C++ 运行库的行为。

<a id="collections"></a>

## 常用容器与撤销操作

包含 `<cpx/collections.hpp>`。下面用两个重叠窗口演示插入、删除以及重复值的处理。偶数个值时，两个接口分别取较低和较高的中间项，可以自行决定取整方式。

```cpp
#include <cpx/collections.hpp>
#include <iostream>

int main() {
    cpx::collections::median_set<int> window;
    for (int x : {2, 2, 9, 4}) window.insert(x);
    std::cout << *window.lower_median() << ' ' << *window.upper_median() << '\n';  // 2 4
    if (!window.erase_one(2)) return 1;
    window.insert(7);
    std::cout << *window.lower_median() << ' ' << *window.upper_median() << '\n';  // 4 7
}
```

- `median_set<T>` 内部维护两个有序多重集合。`insert`、`erase_one` 为 O(log n)，取中间项为 O(1)。删除时只移除一个等值项。空集合返回空指针。
- `min_stack<T>` 支持 `push`、`pop`、`top` 和 `minimum`。入栈均摊 O(1)，其余操作 O(1)。可存储只能移动的值。指针只用于读取，修改容器前应保存需要的值。
- `fold_queue<T, Combine>` 提供 `push`、`front`、`pop` 和 `fold`。`fold` 返回按先进先出顺序合并的 `std::optional<T>`，空队列没有值。元素须可复制，合并须满足结合律。入队和出队均摊 O(1) 次合并，查询最多再合并一次。
- `rollback_dsu(n)` 支持 `unite`、`find`、`connected`、`component_size` 和 `components`。按集合大小合并，查找和合并为 O(log n)。每次真正合并只记录一次改动，`undo()` 用 O(1) 撤销最近的合并。`snapshot()` 返回当前历史深度，`rollback(depth)` 按撤销次数线性回退。深度只对当前历史有效，撤销后再合并会走向新的分支。

<a id="bits"></a>

## 位集合与子集和

包含 `<cpx/bits.hpp>`。`dynamic_bitset(n)` 存储 n 个标记，每 64 位共用一个整数。`test`、`set`、`flip` 为 O(1)，`reset` 清空标记，`flip_all` 反转有效位。`and_with`、`or_with` 和 `xor_with` 要求两个集合等长。

`shift_left(k)` 把标记向较大的下标移动，`shift_right(k)` 反向移动，越界的位被丢弃。`or_shifted(k)` 把原标记与左移 k 位的结果合并。`rank(end)` 统计 `[0, end)` 内的置位数，`select(k)` 返回按下标从小到大数的第 k 个置位位置。二者按需扫描存储字，越界的 `select` 返回 `not_found`。

```cpp
#include <cpx/bits.hpp>
#include <iostream>

int main() {
    auto ok = cpx::bits::subset_sum({3, 6, 9, 65}, 74);
    if (!ok) return 1;
    std::cout << (*ok ? "yes" : "no") << '\n';  // 9 + 65
}
```

`subset_sum(values, target, max_target)` 接受非负整数，每个输入位置最多选一次。目标 0 允许空集。目标上限默认 10,000,000，超限返回 `too_large`。位集合需要 target + 1 位，每个有效输入最多扫描整个集合一次。需要查询哪些项能组合成某个异或值时，使用 `xor_basis`，它可判断 64 位值是否可由已插入值异或得到，支持 `rank`、`contains`、`merge` 和 `maximum(seed)`。

<a id="interval"></a>

## 区间查询与历史版本

包含 `<cpx/interval.hpp>`。按数据修改方式选择结构。

| 结构 | 适用场景 | 时间与空间 |
| --- | --- | --- |
| `lazy_tree` | 整段赋值或增减，求极值以及第一个达到阈值的位置 | 线性建立，更新和查询 O(log n)，空间 O(n) |
| `persistent_array<T>` | 从同一个版本派生多份方案，旧值仍可查 | 线性建立，复制版本 O(1)，每次 `set` 只新增 O(log n) 个节点 |
| `wavelet_matrix<T>` | 固定数据，多次按区间查询排名或频次 | 坐标压缩与建表 O(n log n)。若有 d 种不同值，每层保存 n + 1 个计数，层数为 ⌈log₂ d⌉。查询 O(log(d + 1)) |

```cpp
#include <cpx/interval.hpp>
#include <iostream>

int main() {
    cpx::interval::lazy_tree stock({4, 9, -2, 7, 10});
    if (!stock.add(1, 4, 8) || !stock.assign(2, 5, -4)) return 1;
    auto at = stock.first_at_least(0, 5, 11);
    auto bounds = stock.bounds(0, 5);
    if (!at || !bounds) return 1;
    std::cout << *at << ' ' << bounds->minimum << ' ' << bounds->maximum << '\n';  // 1 -4 17
}
```

`lazy_tree` 使用 64 位有符号整数。更新空区间成功且数据不变，`bounds` 要求非空。`add` 遇到溢出时不会修改任何值。`first_at_least` 在区间中找不到满足条件的位置时返回 `not_found`。`persistent_array::set(i, value)` 返回一个新版本，用 `get(i)` 查询任一版本。`wavelet_matrix` 提供 `kth(l, r, k)`、`count_less(l, r, x)` 和 `frequency(l, r, x)`，k 从 0 开始，可用自定义比较器改变顺序。

<a id="connectivity"></a>

## 图的连通性与遍历

包含 `<cpx/connectivity.hpp>`，直接传入 [`graph::adjacency_list`](ALGORITHMS.md#graph)。下面在节点 0 和 1 之间放两条平行边，删掉其中一条仍可通行。节点 1 与 2、2 与 3 之间各只有一条边。

```cpp
#include <cpx/connectivity.hpp>
#include <iostream>

int main() {
    cpx::graph::adjacency_list g(4, cpx::graph::kind::undirected);
    if (!g.add_edge(0, 1, 1) || !g.add_edge(0, 1, 0) ||
        !g.add_edge(1, 2, 0) || !g.add_edge(2, 3, 1)) return 1;
    auto cuts = cpx::connectivity::cut_vertices_and_bridges(g);
    auto paths = cpx::connectivity::zero_one_bfs(g, 0);
    if (!cuts || !paths || !paths->distance[3]) return 1;
    std::cout << cuts->vertices.size() << ' ' << cuts->edge_ids.size()
              << ' ' << *paths->distance[3] << '\n';  // 2 2 1
}
```

以下四个算法均使用迭代遍历。设图有 V 个顶点、E 条边，时间复杂度均为 O(V + E)。

- `cut_vertices_and_bridges(g)` 只接受无向图。`vertices` 按编号列出割点，`edge_ids` 按添加顺序列出桥的边号。支持自环、平行边和多个连通分量。
- `bipartite_coloring(g)` 给无向图的每个顶点分配 0 或 1，使相邻顶点分属两组。遇到奇环或自环返回 `invalid_data`。
- `zero_one_bfs(g, source)` 求单源最短路，所有边权必须为 0 或 1。`distance[v]` 为空表示不可达，可用 `path_to(v)` 还原经过的顶点。
- `euler_trail(g, start)` 按经过顺序返回 `vertices` 和 `edge_ids`，每条边恰好用一次。有向、无向均可，起点可省略。不存在这样的路线时返回 `not_found`。没有边但有顶点时只返回起点，默认取 0。

<a id="assignment"></a>

## 人员和任务分配

包含 `<cpx/assignment.hpp>`。只有资格限制时用 `maximum_matching`。每个候选方案都有明确成本、且所有人都要分到任务时用 `minimum_cost`。

```cpp
#include <cpx/assignment.hpp>
#include <iostream>

int main() {
    auto plan = cpx::assignment::minimum_cost({{4, 1, 3}, {2, 0, 5}, {3, 2, 2}});
    if (!plan) return 1;
    std::cout << plan->cost;
    for (auto task : plan->column) std::cout << ' ' << task;
    std::cout << '\n';  // 5 1 0 2
}
```

`minimum_cost(cost)` 用匈牙利算法处理 n 行 m 列的成本矩阵。第 i 行选中 `column[i]`，每列至多用一次，示例的总成本为 1 + 2 + 2。负数也是有效成本。行长不一致返回 `invalid_argument`，行多于列返回 `not_found`。时间 O(n²m)。势、约化成本和逐项求和须落在 64 位有符号整数范围内，任何一步溢出都返回 `too_large`。

`maximum_matching(allowed, right_count)` 接受邻接表。`allowed[i]` 列出第 i 个人能做的任务编号，允许重复，编号必须小于 `right_count`。Hopcroft–Karp 算法按层寻找增广路。`count` 是最多能配成的对数，`left`、`right` 分别给出两侧的匹配对象，未匹配项没有值。`cover_left` 和 `cover_right` 合起来是一个最小顶点覆盖，可以用最少的人员和任务节点覆盖全部候选关系。

<a id="suffix"></a>

## 固定文本索引

包含 `<cpx/suffix.hpp>`。`suffix::index` 复制输入，在 O(n log n) 时间、O(n) 空间内建立后缀数组和相邻后缀的最长公共前缀表。适合在同一份文本中反复检索不同的模式。

```cpp
#include <cpx/suffix.hpp>
#include <iostream>

int main() {
    cpx::suffix::index text("banana");
    auto hits = text.occurrences("ana");
    auto distinct = text.distinct_count();
    if (!hits || !distinct) return 1;
    for (auto offset : *hits) std::cout << offset << ' ';
    std::cout << *distinct << '\n';  // 1 3 15
}
```

- `suffix_array()` 按后缀的字典序列出起点，`lcp()[i]` 表示第 i 项与前一项的公共前缀长度，首项为 0。`equal_range(pattern)` 返回后缀数组中的半开区间，查长度 m 的模式最多用 O(m log n) 时间。
- `occurrences(pattern, limit)` 返回从小到大排列的文本偏移，包含重叠匹配。有 k 个结果时，排序还需要 O(k log k) 时间。两种查询都拒绝空模式，列出位置时默认最多返回 1,000,000 项，超过上限返回 `too_large`。
- `longest_repeated()` 给出最长重复子串的 `start` 和 `length`，允许重叠，等长时优先取最早的起点。`distinct_count()` 统计不同的非空子串。
- `longest_common_substring(a, b)` 给出最长公共连续片段在两串中的位置 `first`、`second` 和长度 `length`。等长时选字典序最小的片段，再取各自最早的位置。没有公共片段时长度为 0。`minimal_rotation(text)` 求字典序最小的循环移位起点，空串返回 0。

输入可含任意字节，包括零字节。UTF-8 文本的偏移和长度也按字节计算。把任意重复片段或循环移位结果当作文本显示前，应先检查字符边界。

<a id="spatial"></a>

## 平面近邻检索

包含 `<cpx/spatial.hpp>`，点的类型沿用 `cpx::geometry::point`，坐标为 32 位有符号整数。所有查询都返回输入数组的下标。下面的两个最近点到原点的距离相同，编号小的排在前面。

```cpp
#include <cpx/spatial.hpp>
#include <iostream>

int main() {
    cpx::spatial::kd_tree tree({{4, 1}, {2, 0}, {0, 2}});
    auto ids = tree.k_nearest({0, 0}, 2);
    if (ids.size() != 2) return 1;
    std::cout << ids[0] << ' ' << ids[1] << '\n';  // 1 2
}
```

`kd_tree` 一次建树后可多次查询。建树平均用时 O(n log n)，空间 O(n)，单次查询在最坏情况下可能访问全部节点。

- `nearest(q)` 返回最近点，空树返回 `not_found`。`k_nearest(q, k)` 先按欧氏距离、再按编号升序返回最多 k 个点，k 为 0 时返回空列表。
- `in_box(lo, hi)` 返回矩形内按编号升序排列的点，包含四边。任一维度下界大于上界时返回 `invalid_argument`。
- 只需在原始点集中找最近的一对点时，可调用 `closest_pair(points)`。扫描线算法用时 O(n log n)，等距时取字典序最小的编号对。重复坐标也能组成一对，点数不足两个时返回 `not_found`。距离平方的计算保留第 65 位进位，坐标取极值时仍可以准确比较。

<a id="grid"></a>

## 网格与通行成本

包含 `<cpx/grid.hpp>`。`cost_map::build` 接受非空矩形。格子按 `{行, 列}` 标识，只能上下左右移动。−1 表示障碍，其余格子填入非负的进入成本，起点免费。下面从左上角到右上角，直走只需两步，绕下方走四步更省。

```cpp
#include <cpx/grid.hpp>
#include <iostream>

int main() {
    auto map = cpx::grid::cost_map::build({{1, 9, 1}, {1, 1, 1}});
    if (!map) return 1;
    auto steps = map->distances({{0, 0}});
    auto route = map->shortest_path({0, 0}, {0, 2});
    if (!steps || !(*steps)[0][2] || !route) return 1;
    std::cout << *(*steps)[0][2] << ' ' << route->cost << ' '
              << route->cells.size() << '\n';  // 2 4 5
}
```

- `walkable(p)` 检查位置是否在图内且可通行。`components()` 的 `id` 给出各格子的连通区域编号，障碍没有编号。`sizes` 按编号记录区域大小。
- `distances(sources)` 用多源广度优先搜索求最近起点的步数。至少提供一个可通行的起点，可以重复。障碍和不可达的位置没有步数。
- `shortest_path(start, goal)` 返回最低总成本 `cost` 及包含两端的 `cells`。A* 用曼哈顿距离乘以最小通行成本来估计剩余成本。存在零成本格子时，搜索退化为 Dijkstra 算法。端点无效返回 `invalid_argument`，不可达返回 `not_found`，最低成本超过有符号 64 位上限返回 `too_large`。

设格子数为 N。划分区域和单次遍历网格所需时间均为 O(N)，多源搜索还需读取全部起点。当一条候选路线的成本下界已经超限时，搜索只追踪这条路线的可达性，避免为同一格反复入队。最低成本搜索最坏用时 O(N log N)，辅助空间为 O(N)。

<a id="combinatorics"></a>

## 排列组合与格雷码

包含 `<cpx/combinatorics.hpp>`。按字典序给排列和组合编号，序号从 0 开始。可以直接跳到某个序号，适合分批处理方案。

```cpp
#include <cpx/combinatorics.hpp>
#include <iostream>

int main() {
    auto pick = cpx::combinatorics::combination_at(5, 3, 4);
    if (!pick) return 1;
    auto rank = cpx::combinatorics::combination_rank(5, *pick);
    if (!rank) return 1;
    for (auto i : *pick) std::cout << i << ' ';
    std::cout << *rank << '\n';  // 0 2 4 4
}
```

- `combination_at(n, k, rank)` 和 `combination_rank(n, values)` 在序号和组合之间转换。组合必须由 `[0, n)` 内严格递增的下标组成。`permutation_at(n, rank)` 和 `permutation_rank(values)` 要求每个下标恰好出现一次。全部方案的数量须能用 64 位无符号整数表示，全排列最多支持 20 个元素。
- `next_combination(n, values)` 原地推进。已经是最后一项时成功返回 `false`，保留原值。`for_each_combination(n, k, visit)` 无需预先计算总数，即使总数超限也可以逐项处理。回调通过只读引用接收当前组合，若要保存应复制。回调返回 `false` 可提前结束，调用结果也为成功的 `false`。
- `gray_code(rank)` 和 `gray_rank(code)` 在 64 位序号与格雷码之间转换。相邻序号对应的编码只改变一位，可据此逐步切换一个开关。

<a id="stream"></a>

## 有界内存的流式统计

包含 `<cpx/stream.hpp>`。数据量持续增长时，可按允许的误差和内存上限选择结构。下面用两个计数器筛选高频项。读完四个值后，计数器给出的范围是 1 至 2 次。若需要精确次数，可回到原数据只统计候选项。

```cpp
#include <cpx/stream.hpp>
#include <iostream>

int main() {
    cpx::stream::heavy_hitters<int> items(2);
    for (int id : {7, 1, 2, 7}) {
        if (!items.add(id)) return 1;
    }
    auto count = items.bounds(7);
    std::cout << count.lower << ' ' << count.upper << '\n';  // 1 2
}
```

| 结构 | 适合回答的问题 | 如何解释结果 |
| --- | --- | --- |
| `bloom_filter::create(bit_count, hashes, seed)` | 是否见过某个字节串 | `add(key)` 后，`possibly_contains(key)` 返回真表示可能见过，仍需查原始记录确认。返回假可排除当前集合中的键。`clear()` 清空记录 |
| `count_min_sketch::create(width, depth, seed)` | 某个字节串的累计权重是多少 | `add(key, amount)` 加入非负权重，默认加 1。哈希冲突可能使 `estimate(key)` 偏高。`total()` 是所有成功写入的权重总和 |
| `heavy_hitters<Key>(k)` | 哪些键特别常见 | Misra–Gries 算法保留至多 k 个候选键。读入 N 个值后，出现次数严格超过 N/(k + 1) 的键都在 `candidates()` 中。候选计数是下界，`bounds(key)` 同时给出上下界 |
| `reservoir<T>(k, seed)` | 怎样保留均匀样本 | 逐项调用 `add(value)`，`seen()` 记录已读项数。`sample()` 最多保留 k 项，各输入位置等概率入选。不同标准库即便种子相同也可能产生不同的样本 |

布隆过滤器要求位数大于 0，默认使用 7 个哈希位置。Count-Min Sketch 要求宽度大于 0，默认使用 4 行。哈希位置数和行数均限 1 至 64，种子默认为 0。两种结构都可用 `merge` 合并尺寸、哈希参数和种子相同的实例。过滤器取并集，计数表直接累加，重复合并会重复计数。总权重超过无符号 64 位上限时，计数表保留原值并返回 `too_large`。
