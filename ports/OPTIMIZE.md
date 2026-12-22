# 优化算法

[配方与平台](README.md#packages) · [算法整包](ALGORITHMS.md) · [optlab 命令行示例](../examples/optlab/README.md)

## 先选方法

`cpx/optimize` 0.3.0 提供 16 种优化算法。投影梯度法和 Adam 可以[自动计算梯度](#gradient)。单目标方法返回已评估的最佳方案。多目标方法返回一组互不支配的候选。**这些方法不保证找到全局最优解。** 若问题已有合适的精确算法，例如[最小成本分配](ADVANCED.md#assignment)或[有向无环图上的关键路径](PRACTICAL.md#schedule)，可以先用精确算法。

下表列出 `cpx::optimize` 命名空间里的常用函数。位串表示每个条目选或不选，排列表示每个条目恰好出现一次。最后一列是 [optlab](../examples/optlab/README.md) 的命令开头，完整参数和输出见示例页。

| 任务 | 方法 | C++ 函数 | optlab |
| --- | --- | --- | --- |
| 把一批任务分成两组 | [遗传算法](#genetic) | `binary_genetic` | `balance ga` |
| 决定走访各站点的顺序 | [排列遗传算法](#tour) | `permutation_genetic` | `route ga` |
| 试着翻转一位或反转一段路线 | [自定义邻域的模拟退火](#annealing) | `annealing_search` | `balance sa`、`route sa` |
| 避免反复撤销刚做过的调整 | [禁忌搜索](#tabu) | `binary_tabu`、`permutation_tabu` | `balance tabu`、`route tabu` |
| 在完整费用矩阵上寻找闭环路线 | [蚁群算法](#tour) | `ant_colony` | `route ants` |
| 缩短已有路线 | [2-opt](#two-opt) | `two_opt` | `route 2opt` |
| 在单峰区间内选址 | [黄金分割法](#local) | `golden_section` | `axis golden` |
| 在给定范围内搜索连续参数 | [实数遗传算法](#continuous) | `genetic` | `fit ga` |
| 在单个候选附近逐步探索 | [模拟退火](#annealing) | `simulated_annealing` | `fit sa` |
| 利用不同方案之间的差异调参 | [差分进化](#continuous) | `differential_evolution` | `fit de` |
| 结合个体与群体的最佳位置 | [粒子群](#continuous) | `particle_swarm` | `fit pso` |
| 从已有解继续提高局部精度 | [Nelder–Mead 单纯形法](#simplex) | `nelder_mead` | `fit nm` |
| 逐个试探坐标，无需梯度 | [模式搜索](#local) | `pattern_search` | `fit pattern` |
| 探索多个区域，替换长期停滞的候选 | [人工蜂群](#sampling) | `artificial_bee_colony` | `fit bees` |
| 从较好的样本估计下一轮的分布 | [交叉熵法](#sampling) | `cross_entropy`、`binary_cross_entropy` | `fit ce`、`balance ce` |
| 联合调整相关性较强的参数 | [CMA-ES](#sampling) | `cma_es` | `fit cma` |
| 目标可导，沿下降方向调整并限制参数范围 | [投影梯度法](#gradient) | `projected_gradient` | `fit gd` |
| 利用历史梯度调整每个坐标的步长 | [Adam](#gradient) | `adam` | `fit adam` |
| 同时考虑成本和收益 | [NSGA-II](#pareto) | `binary_nsga2`、`nsga2` | `trade nsga2` |

已有各个方案的得分时，可直接调用 [`pareto_front`](#pareto) 筛选。需要自定义方案类型时，可使用 [`genetic_search`](#genetic)、[`annealing_search`](#annealing) 或 [`tabu_search`](#tabu)。

## 安装

在 cpx 3.0.0-dev.19 的工程目录运行

```sh
cpx add cpx/optimize --offline
```

包含 `<cpx/optimize.hpp>` 后即可使用全部接口。cpx 会同时安装 [`autodiff`](AUTODIFF.md) 和 `core`。该包支持 C++17、三个原生目标和两种 Wasm 目标。原生工程可链接 CMake 目标 `cpx_optimize::optimize`，pkg-config 模块名为 `cpx-optimize`。

旧锁文件仍可原样构建。`optimize 0.1.0` 包含最初的 6 种方法，0.2.0 扩展到 16 种，0.3.0 加入自动求导。升级时按项目的直接依赖修改 `cpx.toml`。只依赖单库时，在 `[dependencies]` 中使用下面的条目。

```toml
optimize = { registry = "cpx", version = "^0.3.0" }
```

通过 `<cpx/algorithms.hpp>` 使用时，改成下面的整包版本。`algorithms` 0.4.0 和 0.5.0 分别固定依赖 `optimize` 0.1.0 和 0.2.0。如果清单同时列出了这两个包，请一起调整约束。

```toml
algorithms = { registry = "cpx", version = "^0.6.0" }
```

运行 `cpx lock --offline` 重新锁定，然后运行 `cpx build --frozen`。独立 C++ 工程也可解压 `cpx-optimize-0.3.0-headers.zip`，将 `include/` 加入编译器的头文件搜索路径。下文每段 C++ 代码都可单独运行。

<a id="genetic"></a>

## 用遗传算法分配任务

有 5 项任务，耗时分别为 8、7、6、5、4。每项任务交给两台机器中的一台。用一位表示一项任务的归属，以两台机器的总耗时之差作为目标。差值为 0 时，已经无法继续改善。

```cpp
#include <cpx/optimize.hpp>
#include <cstdlib>
#include <iostream>
#include <vector>

int main() {
    namespace opt = cpx::optimize;
    const std::vector<int> time{8, 7, 6, 5, 4};
    auto gap = [&](const opt::binary& jobs) {
        int difference = 0;
        for (std::size_t i = 0; i < jobs.size(); ++i)
            difference += jobs[i] ? time[i] : -time[i];
        return std::abs(difference);
    };
    opt::genetic_options o;
    o.seed = 42;
    o.target = 0;
    auto r = opt::binary_genetic(time.size(), gap, o);
    if (!r) return 1;
    std::cout << "gap=" << r->value << '\n';  // gap=0
}
```

`r->best[i]` 给出第 i 项任务的归属。此例有一种解是把 8 和 7 分到一组，把 6、5 和 4 分到另一组。交换两个组的名字不影响结果。

### 选择编码和算子

| 接口 | 第一个候选 | 交叉和变异 |
| --- | --- | --- |
| `genetic(box, score, options)` | 指定起点，未指定的坐标取中点 | 在父代之间插值或适度外推，部分交叉共享混合系数。变异时扰动一个坐标 |
| `binary_genetic(n, score, options)` | n 位全为假 | 每位独立选择父代，变异时翻转一位 |
| `permutation_genetic(n, score, options)` | 从 0 到 n − 1 的自然顺序 | 保留一个父代的连续片段，按另一父代的顺序补齐。变异时反转子段 |

二进制和排列的长度 n 须大于 0。`genetic_options` 默认每代有 64 个个体（`population`）。每次有放回地抽取 2 个候选（`tournament`），选出较优的亲本。保留 1 个精英（`elite`）及其得分，剩余位置由新一代子代填充。种群至少有 2 个个体，锦标赛人数在 1 到种群大小之间，精英数须小于种群大小。

`crossover_rate` 和 `mutation_rate` 分别默认为 0.9 和 0.3，按每个非精英子代独立判断。实数变异最大步长 `mutation_step` 默认为该坐标取值范围的 0.15 倍。这三个参数均在 0 至 1 之间。

### 自定义遗传算法

`genetic_search(init, score, cross, mutate, options)` 接受自己的方案类型。下面把 10 个名额分给两个班。只存第一个班的人数，另一个班自动得到剩余名额。这样每次交叉或变异后，名额总数都等于 10。

```cpp
#include <cpx/optimize.hpp>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    using rng = opt::random_stream;
    auto init = [](std::size_t, rng& r) { return static_cast<int>(r.index(11)); };
    auto benefit = [](int a) { return 100 - (a - 6) * (a - 6); };
    auto cross = [](int a, int b, rng&) { return (a + b) / 2; };
    auto mutate = [](int& a, rng& r) { a = static_cast<int>(r.index(11)); };
    opt::genetic_options o;
    o.direction = opt::goal::maximize;
    o.target = 100;
    o.population = 4;
    auto r = opt::genetic_search(init, benefit, cross, mutate, o);
    if (!r) return 1;
    std::cout << r->best << ' ' << 10 - r->best << '\n';  // 6 4
}
```

`init` 接收从 0 开始的个体编号和随机流，返回一个方案。`cross` 接收两个只读亲本和随机流，返回子代。`mutate` 通过引用修改子代，返回 `void`。方案须可复制和移动。需要始终满足容量、互斥等约束时，可在这些操作中生成或修复可行解。

<a id="annealing"></a>

## 用模拟退火跳出局部最优点

模拟退火从当前解产生邻居。新解较好或得分相同时直接接受。较差时，接受概率为 `exp(-Δ / T)`，其中 Δ 为得分变差的绝对量，T 为当前温度。即使接受了较差的邻居，返回值仍保留历史最佳解。

### 调整连续参数

`simulated_annealing` 在单坐标扰动和多坐标联合扰动之间随机切换。后者适合需要同时改变多个参数的情况。下面从 x = −4、y = 3 出发，寻找离点 (2, −1) 最近的位置。

```cpp
#include <cpx/optimize.hpp>
#include <iomanip>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    opt::box bounds{{-5, 5, -4}, {-5, 5, 3}};
    opt::annealing_options o;
    o.seed = 7;
    o.initial_temperature = 5;
    o.final_temperature = 1e-7;
    auto r = opt::simulated_annealing(bounds, [](const opt::point& x) {
        return (x[0] - 2) * (x[0] - 2) + (x[1] + 1) * (x[1] + 1);
    }, o);
    if (!r) return 1;
    std::cout << std::fixed << std::setprecision(2)
              << r->best[0] << ' ' << r->best[1] << '\n';  // 2.00 -1.00
}
```

初温 `initial_temperature` 默认为 1，终温 `final_temperature` 默认为 1e−6。两者均须为有限正数，终温不能更高。求解器按剩余的评估次数安排几何降温。只有一次邻域尝试时用初温，两次及以上时最后一次用终温。`step` 为初始扰动半径占坐标宽度的比例，默认为 0.25，取值大于 0 且不超过 1。半径随温度比的平方根缩小。

温度和目标函数的数值尺度有关。若典型的劣化量为 10，初温为 10 时接受概率约为 37%。把所有费用从元换成分时，初温和终温也应乘以 100，以保持相同的接受概率。

### 自定义离散邻域

`annealing_search(initial, score, neighbor, options)` 复制当前解，再让 `neighbor` 原地修改副本。若新方案遭到拒绝，当前解保持原样。下面每次交换两个任务，目标是降低所有任务的完成时间之和。

```cpp
#include <cpx/optimize.hpp>
#include <iostream>
#include <utility>
#include <vector>

int main() {
    namespace opt = cpx::optimize;
    auto total = [](const std::vector<int>& tasks) {
        int elapsed = 0, sum = 0;
        for (int t : tasks) {
            elapsed += t;
            sum += elapsed;
        }
        return sum;
    };
    auto swap_two = [](std::vector<int>& tasks, opt::random_stream& rng, double) {
        auto a = rng.index(tasks.size()), b = rng.index(tasks.size() - 1);
        if (b >= a) ++b;
        std::swap(tasks[a], tasks[b]);
    };
    opt::annealing_options o;
    o.target = 13;
    auto r = opt::annealing_search(std::vector<int>{6, 1, 2}, total, swap_two, o);
    if (!r) return 1;
    std::cout << r->value << '\n';  // 13
}
```

邻域回调依次接收可修改的方案、随机流和当前温度，返回 `void`。上例要求至少两个任务。`rng.unit()` 返回 `[0, 1)` 内的实数。`rng.index(n)` 对正整数 n 返回 `[0, n)` 内的下标，n 为 0 时返回 0，调用方须先检查容器是否为空。

<a id="continuous"></a>

## 在同一预算下比较连续优化方法

`box` 的每一项是 `{下界, 上界, 可选初值}`。上下界必须有限，初值须在闭区间内。省略初值时取中点。上下界相等时，求解器固定该坐标，目标函数仍收到完整的 `point`。所有坐标都固定时，只评估一次。

下面给实数遗传算法、差分进化和粒子群相同的参数范围、起点、种子和预算，最小化 `(x - 2)² + (y + 1)²`。

```cpp
#include <cpx/optimize.hpp>
#include <iomanip>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    opt::box bounds{{-5, 5}, {-5, 5}};
    auto loss = [](const opt::point& p) {
        return (p[0] - 2) * (p[0] - 2) + (p[1] + 1) * (p[1] + 1);
    };
    opt::genetic_options ga;
    opt::differential_options de;
    opt::swarm_options swarm;
    ga.seed = de.seed = swarm.seed = 42;
    ga.max_evaluations = de.max_evaluations = swarm.max_evaluations = 5000;
    auto a = opt::genetic(bounds, loss, ga);
    auto b = opt::differential_evolution(bounds, loss, de);
    auto c = opt::particle_swarm(bounds, loss, swarm);
    if (!a || !b || !c) return 1;
    std::cout << std::fixed << std::setprecision(2);
    for (const auto* s : {&*a, &*b, &*c})
        std::cout << s->best[0] << ' ' << s->best[1] << '\n';
}
```

三行分别给出三个求解器找到的坐标。这个问题的已知最优点是 (2, −1)。换成自己的目标函数后，建议保留每种方法的 `value` 和 `evaluations`，再换几个种子比较结果。

- **差分进化**采用 DE/rand/1/bin。对每个目标个体，从其他个体中随机选择 3 个不同的亲本，沿两者的差向量扰动第三个亲本。默认种群 `population` 为 40，至少为 4。缩放因子 `weight` 默认为 0.8，范围为 (0, 2]。交叉率 `crossover_rate` 默认为 0.9，即使设为 0 也会强制选择一个变异坐标。整代更新后再替换亲本。
- **粒子群**根据惯性、个体最佳位置和全群最佳位置更新速度。每轮开始时固定全群最佳位置。粒子数 `population` 默认为 32，至少为 2。`inertia` 默认为 0.729，范围为 [0, 1]。`cognitive`、`social` 均默认为 1.49445，须非负且总和有限。单坐标限速 `max_speed` 默认为坐标宽度的 0.2 倍，范围为 (0, 1]。
- 上述两种方法都把越界坐标反射回允许范围，粒子群还会将对应的速度反向并减半。

<a id="simplex"></a>

## 从已有解继续搜索

Nelder–Mead 法用一组顶点反射、扩展、收缩或缩小单纯形。它适合从已有候选解出发做局部优化。下面将 3000 次评估分成两段，先用遗传算法搜索，再把最佳点设为单纯形法的初值。

```cpp
#include <cpx/optimize.hpp>
#include <iomanip>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    opt::box bounds{{-5, 5, -1.2}, {-3, 6, 1.7}};
    auto loss = [](const opt::point& x) {
        const auto d = x[1] - x[0] * x[0];
        return (1 - x[0]) * (1 - x[0]) + 100 * d * d;
    };
    opt::genetic_options ga;
    ga.max_evaluations = 2500;
    auto first = opt::genetic(bounds, loss, ga);
    if (!first) return 1;
    for (std::size_t i = 0; i < bounds.size(); ++i)
        bounds[i].initial = first->best[i];
    opt::simplex_options local;
    local.max_evaluations = 500;
    auto last = opt::nelder_mead(bounds, loss, local);
    if (!last) return 1;
    std::cout << std::fixed << std::setprecision(3)
              << last->best[0] << ' ' << last->best[1] << '\n';  // 1.000 1.000
}
```

初始单纯形在每个自由坐标上偏移一次。`step` 默认为坐标宽度的 0.1 倍，范围为 (0, 1]。所有顶点与最佳顶点之间的坐标差和得分差同时达到容差要求时停止。`tolerance` 是相对于各坐标宽度的容差，默认为 1e−9。`value_tolerance` 是目标值的绝对容差，默认为 1e−12。两者都须为有限非负数。这种局部搜索不使用随机种子。

<a id="tour"></a>

## 优化闭环路线

`ant_colony` 接受非空的 n × n 费用矩阵。费用必须非负且有限，允许两个方向的费用不同。结果的 `best` 恰好包含每个顶点一次，`value` 包括最后一个顶点回到起点的费用。单个顶点的环路费用为 0。

下面在同一张有向图上运行蚁群算法和排列遗传算法。路线 0 → 1 → 2 → 3 → 0 的总费用为 10。每个顶点都选择了费用最低的出边，所以此例可以把 10 设为提前停止目标。

```cpp
#include <cpx/optimize.hpp>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    opt::cost_matrix costs{{0, 1, 7, 8}, {9, 0, 2, 7},
                           {8, 7, 0, 3}, {4, 8, 8, 0}};
    opt::ant_options ants;
    opt::genetic_options ga;
    ants.target = ga.target = 10;
    auto a = opt::ant_colony(costs, ants);
    auto g = opt::permutation_genetic(costs.size(), [&](const opt::permutation& p) {
        return opt::tour_cost(costs, p);
    }, ga);
    if (!a || !g) return 1;
    std::cout << a->value << ' ' << g->value << '\n';  // 10 10
}
```

`tour_cost(costs, order)` 检查矩阵尺寸、排列和所选边的费用。输入中不要重复写入起点。`ant_options::start` 指定蚂蚁的起点，默认为 0。排列遗传算法返回的排列可以从其他顶点开始。

- `ants` 默认为 24，表示每轮构造的路线数。每条完整路线计为一次评估。每轮结束后，算法对信息素做衰减，再增强本轮最佳路线和历史最佳路线。`evaporation` 默认为 0.25，范围为 (0, 1]。
- `trail_weight` 和 `heuristic_weight` 分别控制信息素和边费用的影响，默认为 1 和 2，均须有限且非负。`exploration` 表示忽略权重、均匀选择下一个顶点的概率，范围为 [0, 1]。当 n 大于 2 时，默认值为 `min(0.2, 2 / (n - 2))`。每条路线平均最多有两次这样的随机选择。
- 密集矩阵和辅助表各占 O(n²) 空间，构造一条路线需要 O(n²) 时间。站点较多时，请先减小评估预算。

<a id="local"></a>

## 一维搜索和逐坐标试探

能确定函数在给定区间内只有一个谷底时，可用黄金分割法。多个变量且评分有折点时，可先试模式搜索。下面两个问题分别求离 1.75 最近的实数、离 (2, −1) 曼哈顿距离最小的点。

```cpp
#include <cpx/optimize.hpp>
#include <cmath>
#include <iomanip>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    auto a = opt::golden_section({-5, 5}, [](double x) {
        return (x - 1.75) * (x - 1.75);
    });
    auto b = opt::pattern_search({{-5, 5}, {-5, 5}}, [](const opt::point& p) {
        return std::abs(p[0] - 2) + std::abs(p[1] + 1);
    });
    if (!a || !b) return 1;
    std::cout << std::fixed << std::setprecision(3)
              << a->best << ' ' << b->best[0] << ' ' << b->best[1] << '\n';
}
```

输出为 `1.750 2.000 -1.000`。两种方法都使用确定的试探顺序。

- `golden_section` 以一个 `bound` 为输入，回调和结果中的 `best` 都使用 `double`。先评估初值或中点，预算允许时还会评估两端。每次缩短区间时复用一个内点的得分。`golden_options::tolerance` 表示剩余宽度与初始宽度之比，默认为 1e−10，范围为 [0, 1]。若存在多个谷底，缩小区间时可能排除更好的谷底。
- `pattern_search` 依次沿各个自由坐标试探。若一轮有改进，再沿本轮位移向前走一步。没有改进时，将步长乘以 `shrink`。如果所有试探点都因舍入或边界限制与当前点重合，搜索立即停止。`pattern_options` 中 `step` 默认为 0.25，`shrink` 为 0.5，`tolerance` 为 1e−9。步长和容差均按各坐标宽度计算。要求 `0 < tolerance ≤ step ≤ 1` 且 `0 < shrink < 1`。

<a id="tabu"></a>

## 用禁忌搜索调整已有方案

禁忌搜索在一轮中比较多个邻居，选择允许的最佳动作。即使这一轮的分数变差，也会从新位置继续搜索。最近采用的动作会暂时禁用，避免立即撤销。若某个动作能刷新本轮开始前的历史最佳值，允许破例采用。

下面从已有的二进制选择出发，希望恰好选中 5 项。交叉熵法也能处理同一个评分函数，它根据高分样本更新每一位被选中的概率。

```cpp
#include <cpx/optimize.hpp>
#include <algorithm>
#include <cstdlib>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    auto error = [](const opt::binary& x) {
        int n = static_cast<int>(std::count(x.begin(), x.end(), true));
        return std::abs(n - 5);
    };
    opt::tabu_options t;
    opt::entropy_options e;
    t.target = e.target = 0;
    auto a = opt::binary_tabu({true, true, false, false, false, false}, error, t);
    auto b = opt::binary_cross_entropy(6, error, e);
    if (!a || !b) return 1;
    std::cout << a->value << ' ' << b->value << '\n';  // 0 0
}
```

- `binary_tabu` 每次翻转一位。`permutation_tabu` 每次交换两个位置，输入须是从 0 到 n − 1 的完整排列。两者都要求非空初值。
- `tabu_search(initial, moves, score, apply, options)` 可用于自定义方案。`moves` 是正整数，`apply(state&, id)` 原地修改副本并返回 `void`。动作编号从 0 开始。每个编号的含义应固定，同一动作连续执行两次应恢复原方案。
- `tabu_options::tenure` 默认禁用 5 轮，设为 0 可关闭。`candidates` 为 0 时试遍所有动作。正数表示每轮最多抽取多少个不同动作。若抽中的动作都被禁用，先放行最久未用的动作。检查禁忌动作是否破例时也消耗评估次数。
- 排列有 n(n − 1)/2 个交换动作。即使每轮只抽样，仍要为全部动作保存编号和最近使用轮次。`max_cells` 会限制动作数。

<a id="two-opt"></a>

## 用 2-opt 缩短已有路线

`two_opt(costs, initial, options)` 保留起点，反转其余站点中的连续片段，每轮选择改进最多的路线。给定路线含有交叉边时，反转一个片段就可能缩短总路程。下面把费用为 18 的路线缩短到 14。

```cpp
#include <cpx/optimize.hpp>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    opt::cost_matrix costs{{0, 5, 3, 4}, {5, 0, 4, 3},
                           {3, 4, 0, 5}, {4, 3, 5, 0}};
    auto a = opt::two_opt(costs, {0, 1, 2, 3});
    opt::tabu_options t;
    t.target = 14;
    auto b = opt::permutation_tabu({0, 1, 2, 3}, [&](const opt::permutation& order) {
        return opt::tour_cost(costs, order);
    }, t);
    if (!a || !b) return 1;
    std::cout << a->initial_value << ' ' << a->value << ' ' << b->value << '\n';
}
```

费用矩阵的要求与[蚁群算法](#tour)相同。省略 `initial` 或传入空排列时，按自然顺序出发。传入蚁群算法或排列遗传算法的 `best` 即可继续改进。每条完整路线计一次评估。反转后会重算所有边的费用，适用于非对称矩阵。完整一轮最多检查 O(n²) 条路线，共需 O(n³) 时间。没有可改进的片段时返回 `converged`。

<a id="sampling"></a>

## 按样本调整搜索范围

人工蜂群在不同候选之间试探。交叉熵法为每个参数单独拟合分布。当多个参数需要同步变化时，可以用协方差矩阵自适应进化策略（CMA-ES）。下面求解两项误差同时为 0 的位置。

```cpp
#include <cpx/optimize.hpp>
#include <iomanip>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    opt::box domain{{-5, 5}, {-5, 5}};
    auto error = [](const opt::point& x) {
        double a = x[0] + x[1] - 1, b = x[0] - x[1] - 3;
        return a * a + 2 * b * b;
    };
    auto bees = opt::artificial_bee_colony(domain, error);
    auto ce = opt::cross_entropy(domain, error);
    auto cma = opt::cma_es(domain, error);
    if (!bees || !ce || !cma) return 1;
    std::cout << std::fixed << std::setprecision(2);
    for (const auto* s : {&*bees, &*ce, &*cma})
        std::cout << s->best[0] << ' ' << s->best[1] << '\n';
}
```

这三行的示例结果均为 `2.00 -1.00`。实际使用时请检查得分和评估次数。

### 人工蜂群

`bee_options::population` 是食物源数量，默认为 32，至少为 2。每轮先依次扰动每个食物源的一个坐标，再进行同样次数的跟随搜索。每次在两个不同的食物源中选择得分较好的一个。`abandon_after` 默认是 40，须为正数。某个食物源连续试探失败达到阈值后，侦察蜂每轮最多重置一个停滞最久的食物源。重置不会清除历史最佳解。

### 交叉熵

`entropy_options` 默认每轮采样 64 个方案（`population`），选最好的 8 个（`elite`）估计下一轮的分布。要求 `1 ≤ elite < population`。`smoothing` 是新估计值的权重，默认为 0.75，取值大于 0 且不超过 1。

- `cross_entropy` 为每个自由坐标维护正态分布。归一化后的初始标准差 `initial_spread` 默认为 0.25，须大于 0 且不超过 1。标准差下限 `spread_floor` 默认为 1e−8，可设在 0 到初始标准差之间。
- `binary_cross_entropy` 从全为假的方案开始，其余初始样本的每一位以 0.5 的概率为真。`probability_floor` 同时限制取真和取假的最小概率，默认为 0.02，范围为 [0, 0.5]。

### CMA-ES

`cma_es` 用完整的协方差矩阵估计不同坐标之间的关联。实现采用正权重重组、累积步长控制和协方差更新，算法依据见 Hansen 的 [CMA-ES 教程附录 A](https://arxiv.org/pdf/1604.00772#page=28)。越界样本投影到最近端点，更新时使用投影后的实际位移。

`cma_options::population` 为 0 时，种群数为 4 加上 3 ln(d) 的向下取整值，d 是自由坐标数。手动设置时至少为 4。初始标准差 `sigma` 默认为 0.3，范围为 (0, 1]。最长主轴的标准差降到 `tolerance` 或浮点精度下限时停止。容差默认为 1e−10，范围为 [0, 1]。

协方差矩阵需要 d² 个元素，另有多张同等大小的工作表。每轮的矩阵分解需要 O(d³) 时间。维数较高时可先试按坐标独立建模的 `cross_entropy`。

<a id="gradient"></a>

## 怎样让投影梯度法和 Adam 自动求导

把目标写成接受 `const auto&` 的函数，只返回一个标量。下面两个求解器都从 (0, 0) 出发，最小化 (x − 2)² + (y + 1)²。参数依次是每个坐标的允许范围、目标函数和可省略的求解器配置。

```cpp
#include <cpx/optimize.hpp>
#include <iomanip>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    opt::box bounds{{-5, 5}, {-5, 5}};
    auto loss = [](const auto& p) {
        const auto a = p[0] - 2;
        const auto b = p[1] + 1;
        return a * a + b * b;
    };
    auto gd = opt::projected_gradient(bounds, loss);
    auto adam = opt::adam(bounds, loss);
    if (!gd || !adam) return 1;
    std::cout << std::fixed << std::setprecision(2);
    for (const auto* s : {&*gd, &*adam})
        std::cout << s->best[0] << ' ' << s->best[1] << ' ' << s->value << '\n';
}
```

两行都输出 `2.00 -1.00 0.00`。`best` 是找到的最佳参数，`value` 是对应的函数值。只想查看某一点的梯度时，可用 [`cpx::autodiff::value_and_gradient`](AUTODIFF.md)。每个试探点只调用一次目标函数，函数值和全部偏导合计一次评估。

两个求解器都在编译时识别回调类型。对支持普通数值和前向变量的泛型目标，最多 4 个坐标且 `max_cells` 至少为坐标数的 4 倍时使用前向模式。其他可求导目标使用反向模式，输入与运算节点合计不得超过 `max_cells`，否则返回 `too_large`。工作区在同一次搜索中反复使用。

中间量要保留求导类型，数学函数可写成 `using std::sin;` 后接 `sin(p[0])`。仅接受 `const opt::point&` 并返回 `double` 的回调无法传播导数。请将它[改成泛型函数](AUTODIFF.md#callbacks)或提供解析梯度。要在求导过程中返回错误，可显式接收 `const cpx::autodiff::variables&` 并返回 `cpx::result<cpx::autodiff::var>`。

### 已有解析梯度时怎么用

原有回调仍可一次返回得分与全部偏导数，类型为 `value_gradient` 或 `cpx::result<value_gradient>`。若两种回调都可用，求解器优先使用手写梯度。下面把第一个坐标限制在 [−5, 1]。无约束时它的最优值为 2，加入约束后最优值为 1。

```cpp
#include <cpx/optimize.hpp>
#include <iomanip>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    opt::box bounds{{-5, 1, -3}, {-2, 2, 1}};
    auto loss = [](const opt::point& p) {
        double a = p[0] - 2, b = p[1] + 0.5;
        return opt::value_gradient{a * a + b * b, {2 * a, 2 * b}};
    };
    auto a = opt::projected_gradient(bounds, loss);
    auto b = opt::adam(bounds, loss);
    if (!a || !b) return 1;
    std::cout << std::fixed << std::setprecision(2);
    for (const auto* s : {&*a, &*b})
        std::cout << s->best[0] << ' ' << s->best[1] << ' ' << s->value << '\n';
}
```

两行都输出 `1.00 -0.50 1.00`。**梯度按原始坐标和原始得分计算。** 最大化时也不用自行变号。固定坐标仍需提供有限导数，可填 0。梯度长度与参数个数不符、出现无穷大或非数值（NaN）时，返回 `invalid_data`。

### 步长、边界和停止条件

两个求解器都会把越界坐标投影到允许范围。若某个坐标已到边界，且改进方向朝外，该分量按 0 处理。处理后各分量绝对值均不超过 `tolerance` 时返回 `converged`。容差默认为 1e−8，须为有限非负数。

- **投影梯度法**。`gradient_options::step` 是初始步长，默认为 1。一步没有充分改善时，步长乘以 `shrink`，默认乘以 0.5。`armijo` 是充分改善条件中的系数，默认为 1e−4。两个系数均在 (0, 1) 内。每个试探点都计入评估次数。若回退 `max_backtracks` 次后仍不能接受新点，或步长小到坐标不再变化，返回 `stalled`。默认最多回退 40 次。
- **Adam**。`adam_options::learning_rate` 默认为 0.01。`beta1` 和 `beta2` 分别为一阶矩和二阶矩的衰减系数，默认为 0.9 和 0.999，均在 [0, 1) 内。算法校正初期估计的偏差，并在分母中加入 `epsilon`，默认为 1e−8。初始步长、学习率和 `epsilon` 都须为有限正数。

<a id="pareto"></a>

## 同时比较多个目标

费用低和收益高可能互相冲突。如果方案 A 在所有目标上都不比 B 差，且至少一项更好，就说 A 支配 B。未被其他方案支配的一组候选构成帕累托前沿。它保留了取舍，供调用方按预算等条件再选一个方案。

### 从已有记录中筛选

给出每个候选的分数向量和每列的优化方向。`pareto_front` 返回输入行号，按各列的优先方向依次排序。分数完全相同的行只保留最早的一行。

```cpp
#include <cpx/optimize.hpp>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    auto ids = opt::pareto_front({{2, 5}, {3, 4}, {4, 7}, {2, 5}},
                                 {opt::goal::minimize, opt::goal::maximize});
    if (!ids) return 1;
    for (auto i : *ids) std::cout << i << '\n';  // 0、2
}
```

第 1 行比第 0 行贵，收益还更低。第 3 行与第 0 行相同。给定完整数据时，这一步会精确筛选。两个目标时先排序再扫描，n 行数据需要 O(n log n) 时间。目标数 m 大于 2 时，最坏需要 O(mn²) 时间。

### 从组合中搜索

非支配排序遗传算法 II（NSGA-II）先按支配关系分层，同层内优先保留目标空间里分布较稀疏的候选。它可用于位串（`binary_nsga2`）和有界实数向量（`nsga2`）。下面给出 3 个可选项目，求费用尽量低、收益尽量高的组合。

```cpp
#include <cpx/optimize.hpp>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    opt::nsga_options o;
    o.directions = {opt::goal::minimize, opt::goal::maximize};
    o.max_evaluations = 128;
    auto r = opt::binary_nsga2(3, [](const opt::binary& x) {
        return opt::point{2.0 * x[0] + 3.0 * x[1] + 4.0 * x[2],
                          5.0 * x[0] + 4.0 * x[1] + 7.0 * x[2]};
    }, o);
    if (!r) return 1;
    for (const auto& item : r->front)
        std::cout << item.values[0] << ' ' << item.values[1] << '\n';
}
```

该示例得到了 (0, 0)、(2, 5)、(4, 7)、(5, 9)、(6, 12) 和 (9, 16)。每个条目的 `state` 保存方案，`values` 保存各目标得分，`evaluation` 是第一次取得该组得分的评估序号。

只需把长度改为 `box`，把位串回调改为连续变量回调，就能搜索连续参数。下面的两个目标分别希望 x 接近 0 和 1。

```cpp
#include <cpx/optimize.hpp>
#include <iostream>

int main() {
    namespace opt = cpx::optimize;
    opt::nsga_options o;
    o.max_evaluations = 200;
    auto r = opt::nsga2({{0, 1}}, [](const opt::point& p) {
        double x = p[0];
        return opt::point{x * x, (1 - x) * (1 - x)};
    }, o);
    if (!r || r->front.empty()) return 1;
    std::cout << r->evaluations << ' ' << r->iterations << '\n';  // 200 3
}
```

`nsga_options` 默认有两个最小化目标。`directions` 至少要给出两个方向，每次评分须按相同的顺序返回有限得分，类型为 `point` 或 `cpx::result<point>`。目标数不符或出现无穷大、非数值时返回 `invalid_data`。

- 种群数 `population` 默认为 64，至少为 2。交叉率 `crossover_rate`、变异率 `mutation_rate` 和连续变异步长 `mutation_step` 分别为 0.9、0.3 和 0.15，范围为 [0, 1]。二进制搜索先试全不选，再试全选。连续搜索从给定起点或中点开始。
- `seed` 默认为 0。`max_evaluations` 默认为 10,000。`iterations` 只统计开始繁殖后的轮次，最后一轮不满一代时也会更新前沿。所有实数坐标都固定时只评估一次。多目标结果没有单一最佳分数，不设置 `target` 或 `stall_evaluations`。
- **返回的是所有已评估方案中的非支配集合。** 尚未搜索到的方案可能更好。前沿与繁殖种群分开保存，条目数可以超过种群数。设 w 为完整方案长度和目标数中的较大者，`2 × population × w` 和每轮更新后的 `front.size() × w` 均不能超过 `max_cells`，默认上限为 1,000,000。超过时返回 `too_large`，不会静默丢弃方案。

<a id="controls"></a>

## 预算、返回值和错误处理

单目标方法使用 `options` 或其派生配置。默认最小化。要最大化收益，设置 `o.direction = cpx::optimize::goal::maximize`，得分保持原来的符号。普通评分函数接收只读方案，可返回数值或 `cpx::result<数值类型>`。求解器把得分转成 `double`，超过 2⁵³ 的相邻整数可能无法区分。评分函数应对同一方案给出稳定的值。[梯度回调](#gradient)和[多目标回调](#pareto)另有返回格式。

| 设置 | 默认值 | 含义 |
| --- | --- | --- |
| `seed` | 0 | 64 位随机种子。随机算法每次调用创建独立随机流 |
| `max_evaluations` | 10,000 | 评估次数的硬上限，须为正数。初始解、初始种群和被拒绝的候选都计入预算 |
| `target` | 不设置 | 最小化时达到或低于目标，最大化时达到或高于目标，即停止 |
| `stall_evaluations` | 0 | 连续多少次评估没有严格改善就停止。0 表示关闭 |
| `max_cells` | 1,000,000 | 限制单张稠密表的元素数，也限制[自动求导](#gradient)的切向分量数或反向节点数。自定义方案内部的内存由调用方控制 |

返回类型是 `cpx::result<solution<State>>`。先检查 `if (!r)`，失败时读取 `r.error().code`。成功时通过 `r->best` 取方案，用 `r->value` 取最佳得分。得分相同时保留最早出现的方案。即使预算在一代中途用完，当前已评估的候选仍参与比较。

- `initial_value` 是第一个候选的得分。`evaluations` 是实际评估次数。`best_evaluation` 从 1 开始，表示首次取得最佳得分的评估序号。
- `iterations` 是已开始的轮数，不计初始化。种群法的一代、退火的一次提议、蚁群的一批路线、单纯形的一轮变换各算一轮。比较方法时应以评估次数为准。
- `reason` 依次区分 `target`、`budget`、`stalled` 和 `converged`。同一次评估满足多个条件时按此顺序判断。`converged` 表示满足局部停止条件或输入只有一个可选方案。投影梯度法回退失败时也会返回 `stalled`。
- 非法参数返回 `invalid_argument`，评分函数返回无穷大或非数值（NaN）时返回 `invalid_data`。评分函数主动返回的错误会原样传递。表过大、路线费用或权重运算超出表示范围时返回 `too_large`。

无导数的连续优化方法在单位区间内搜索。梯度法直接使用原始坐标。单目标种群法的表规模为种群数乘自由坐标数，位串和排列按完整长度计算。单纯形在 d 个自由坐标上需要 (d + 1) × d 个位置。多张表可以同时存在，`max_cells` 不限制总字节数。Wasm 工程应按实例内存调整维数、种群和站点数。

**复现实验时保存输入、配置、种子和库版本。** 同一构建、相同输入和确定性的评分函数可以复现搜索结果。不同平台的浮点运算和数学函数可能带来微小差异，进而改变后续搜索路径。处理实际问题时可先在小样本上用穷举核对，再在相同预算下比较多个种子。
