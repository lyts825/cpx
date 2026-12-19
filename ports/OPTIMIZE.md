# 优化算法

[配方与平台](README.md#packages) · [算法整包](ALGORITHMS.md) · [optlab 命令行示例](../examples/optlab/README.md)

## 先选方法

`cpx/optimize` 提供 6 种不需要导数的优化算法。目标函数给候选方案打分，求解器返回评估过的最佳方案。**这些方法不保证找到全局最优解。** 若问题已有合适的精确算法，例如[最小成本分配](ADVANCED.md#assignment)或[有向无环图上的关键路径](PRACTICAL.md#schedule)，可以先用精确算法。

| 任务 | 建议先用 | 输入 |
| --- | --- | --- |
| 给一批任务分组，决定哪些条目入选 | [二进制遗传算法](#genetic) | 位数和评分函数 |
| 调整顺序，每个条目恰好出现一次 | [排列遗传算法](#tour) | 元素个数和评分函数 |
| 试着交换两项、移动一批任务 | [模拟退火](#annealing) | 初始方案、评分函数和邻域操作 |
| 在有限范围内调整连续参数 | [实数遗传算法、差分进化、粒子群](#continuous) | 参数上下界和评分函数 |
| 从已有解继续提高局部精度 | [Nelder–Mead 单纯形法](#simplex) | 参数上下界、起点和评分函数 |
| 走访所有站点并回到起点 | [蚁群算法](#tour) | 完整的费用矩阵，可不对称 |

## 安装

在 cpx 3.0.0-dev.17 的工程目录运行

```sh
cpx add cpx/optimize --offline
```

包含 `<cpx/optimize.hpp>` 后即可使用全部接口。该包只依赖 `cpx/core`，支持 C++17、三个原生目标和两种 Wasm 目标。原生工程可链接 CMake 目标 `cpx_optimize::optimize`，pkg-config 模块名为 `cpx-optimize`。

已有工程可保留旧版 `algorithms`，单独添加 `optimize`。要通过 `<cpx/algorithms.hpp>` 使用优化算法，请将 `cpx.toml` 的 `[dependencies]` 中原有整包条目改为

```toml
algorithms = { registry = "cpx", version = "^0.4.0" }
```

运行 `cpx lock --offline` 重新锁定，然后运行 `cpx build --frozen`。独立 C++ 工程也可解压 `cpx-optimize-0.1.0-headers.zip`，将 `include/` 加入编译器的头文件搜索路径。下文每段 C++ 代码都可单独运行。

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

<a id="controls"></a>

## 预算、返回值和错误处理

所有求解器都接受继承自 `options` 的配置对象。默认最小化。要最大化收益，设置 `o.direction = cpx::optimize::goal::maximize`，得分保持原来的符号。评分函数接收只读方案，可返回数值或 `cpx::result<数值类型>`。求解器把得分转成 `double`，超过 2⁵³ 的相邻整数可能无法区分。评分函数应对同一方案给出稳定的值。

| 设置 | 默认值 | 含义 |
| --- | --- | --- |
| `seed` | 0 | 64 位随机种子。每次调用创建独立随机流 |
| `max_evaluations` | 10,000 | 评估次数的硬上限，须为正数。初始解、初始种群和被拒绝的候选都计入预算 |
| `target` | 不设置 | 最小化时达到或低于目标，最大化时达到或高于目标，即停止 |
| `stall_evaluations` | 0 | 连续多少次评估没有严格改善就停止。0 表示关闭 |
| `max_cells` | 1,000,000 | 限制单张稠密表中的元素数。自定义方案内部的内存由调用方控制 |

返回类型是 `cpx::result<solution<State>>`。先检查 `if (!r)`，失败时读取 `r.error().code`。成功时通过 `r->best` 取方案，用 `r->value` 取最佳得分。得分相同时保留最早出现的方案。即使预算在一代中途用完，当前已评估的候选仍参与比较。

- `initial_value` 是第一个候选的得分。`evaluations` 是实际评估次数。`best_evaluation` 从 1 开始，表示首次取得最佳得分的评估序号。
- `iterations` 是已开始的轮数，不计初始化。种群法的一代、退火的一次提议、蚁群的一批路线、单纯形的一轮变换各算一轮。比较方法时应以评估次数为准。
- `reason` 依次区分 `target`、`budget`、`stalled` 和 `converged`。同一次评估满足多个条件时按此顺序判断。`converged` 表示单纯形满足容差，或输入只有一个可选方案。
- 非法参数返回 `invalid_argument`，评分函数返回无穷大或非数值（NaN）时返回 `invalid_data`。评分函数主动返回的错误会原样传递。表过大、路线费用或权重运算超出表示范围时返回 `too_large`。

连续变量按各自的范围映射到单位区间。种群法的表规模为种群数乘自由坐标数，位串和排列按完整长度计算。单纯形在 d 个自由坐标上需要 (d + 1) × d 个位置。多张表可以同时存在，`max_cells` 不限制总字节数。Wasm 工程应按实例内存调整维数、种群和站点数。

**复现实验时保存输入、配置、种子和库版本。** 同一构建、相同输入和确定性的评分函数可以复现搜索结果。不同平台的浮点运算和数学函数可能带来微小差异，进而改变后续搜索路径。处理实际问题时可先在小样本上用穷举核对，再在相同预算下比较多个种子。
