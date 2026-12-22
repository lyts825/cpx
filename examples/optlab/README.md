# optlab

用同一组输入比较不同的优化方法。这个 C++17 示例用 [`cpx/optimize`](../../ports/OPTIMIZE.md) 搜索方案，用 `cpx/args` 读取命令行。

## 先试一次

在本目录用 cpx 3.0.0-dev.19 运行

```sh
cpx run --frozen -- balance ga 8 7 6 5 4
```

```text
loads=15,15 first 0 1
```

这里有 5 项任务，编号从 0 开始。遗传算法把前两项分给第一台机器，耗时 8 + 7。其余三项交给第二台，耗时 6 + 5 + 4。两台机器都需要 15 个时间单位。省略命令和参数时，程序也会运行这个例子。

## 切换算法

把表中第一列接在 `cpx run --frozen --` 后面。遇到以负号开头的数据，在它前面再写一个 `--`，告诉 optlab 后面都是数据。

| 命令和参数 | 方法 | 示例输出 |
| --- | --- | --- |
| `balance ga 8 7 6 5 4` | 二进制遗传算法 | `loads=15,15 first 0 1` |
| `balance sa 8 7 6 5 4` | 模拟退火，每次切换一项任务 | `loads=15,15 first 0 1` |
| `balance tabu 8 7 6 5 4` | 禁忌搜索 | `loads=15,15 first 0 1` |
| `balance ce 8 7 6 5 4` | 二进制交叉熵法 | `loads=15,15 first 0 1` |
| `route ants 0:0 3:0 3:4 0:4` | 蚁群算法 | `length=14.0000 route 0 1 2 3 0` |
| `route ga 0:0 3:4 3:0 0:4` | 排列遗传算法 | `length=14.0000 route 0 2 1 3 0` |
| `route sa 0:0 3:4 3:0 0:4` | 模拟退火，每次反转一段路线 | `length=14.0000 route 0 2 1 3 0` |
| `route 2opt 0:0 3:4 3:0 0:4` | 2-opt 路线改进 | `length=14.0000 route 0 2 1 3 0` |
| `route tabu 0:0 3:4 3:0 0:4` | 禁忌搜索，每次交换两个站点 | `length=14.0000 route 0 2 1 3 0` |
| `fit ga 10 --polish 0:1 1:3 2:5` | 实数遗传算法，再做局部搜索 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit sa 10 --polish 0:1 1:3 2:5` | 模拟退火，再做局部搜索 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit de 10 0:1 1:3 2:5` | 差分进化 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit pso 10 -- -1:-1 0:1 1:3` | 粒子群 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit nm 10 0:1 1:3 2:5` | Nelder–Mead 单纯形法 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit bees 10 0:1 1:3 2:5` | 人工蜂群 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit ce 10 0:1 1:3 2:5` | 交叉熵法 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit cma 10 0:1 1:3 2:5` | CMA-ES | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit pattern 10 0:1 1:3 2:5` | 模式搜索 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit gd 10 0:1 1:3 2:5` | 投影梯度下降 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit adam 10 0:1 1:3 2:5` | Adam | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `axis golden -- -1:4 5:4` | 黄金分割搜索 | `x=2.0000 distance=10.0000` |

- **分配任务**。`balance` 接受 1 至 256 个正整数，每个不超过 4,294,967,295。目标是让两台机器的负载差尽量小。`first` 列出与任务 0 同组的任务编号。
- **规划闭环路线**。`route` 接受 2 至 64 个 `x:y` 坐标。每个站点只输入一次。程序按欧氏距离计费，输出从站点 0 出发、经过每个站点后回到 0 的路线。反向走费用相同时，程序让编号较小的相邻站点排在前面。
- **拟合直线**。`fit` 后面依次给出算法、正数上限 L 和 2 至 256 个 `x:y` 样本。程序拟合 y = ax + b，让均方误差 `mse` 尽量小。斜率 a 和截距 b 都从 0 开始，搜索范围均为 [−L, L]。输出保留四位小数，`0.0000` 也可能是舍入结果。
- **沿线选址**。`axis` 接受 2 至 256 个 `x:y` 坐标，在最小和最大横坐标之间找一个点 (x, 0)，使它到各站点的直线距离之和尽量小。示例中，(2, 0) 到两站的距离都是 5。

坐标、样本值和 L 支持有限十进制数和科学计数法。运行 `cpx run --frozen -- --help` 查看语法。参数错误返回退出码 2，超出数值范围或工作量上限返回 1。

## 两种梯度算法共用一个损失函数

在 [`fit` 的实现](src/main.cpp)中，11 种拟合方法共用一个均方误差函数。输入 `p[0]` 和 `p[1]` 分别是斜率和截距。`fit gd` 和 `fit adam` 用[自动求导](../../ports/AUTODIFF.md)同时计算这两个参数的偏导，每个点只调用一次损失函数。其余 9 种方法用普通 `double` 计算同一个函数值。

替换拟合公式时，将与参数有关的中间量保留为 `auto`，让累加器沿用输入的标量类型。无需另写梯度函数。已有解析梯度的项目可继续使用[手写梯度回调](../../ports/OPTIMIZE.md#gradient)。

## 比较成本与收益

`trade nsga2` 接受 1 至 32 个 `成本:收益`，每项最多选一次。成本和收益均为 0 至 4,294,967,295 之间的整数。下面的例子同时追求更低的成本和更高的收益。

```sh
cpx run --frozen -- trade nsga2 --budget 128 --stats 2:5 3:4 4:7
```

```text
cost=0 gain=0 take -
cost=2 gain=5 take 0
cost=4 gain=7 take 2
cost=5 gain=9 take 0 1
cost=6 gain=12 take 0 2
cost=9 gain=16 take 0 1 2
seed=0 evaluations=128 front=6 stop=budget
```

`take` 后面的编号从 0 开始，`-` 表示一项也不选。只选第 1 项要花 3，收益为 4。只选第 0 项花得更少，收益却更高，所以结果省略了单选第 1 项的方案。如果最多能花 6，表中收益最高的方案是选第 0 和第 2 项，共得 12。

`front=6` 表示这次搜索保留了 6 个互不支配的方案。NSGA-II 可能漏掉其他有价值的组合，尤其在预算较小时。

## 控制搜索成本

```sh
cpx run --frozen -- balance ga --budget 1 --seed 73 --stats 8 7
```

```text
loads=15,0 first 0 1
seed=73 evaluations=1 best_at=1 stop=budget
```

只有一次评估机会，程序检查完初始分组就停止了。`evaluations` 表示实际评估次数，单目标搜索的 `best_at` 是首次找到最佳方案的评估序号。`stop=budget` 表示预算用尽，`target` 表示达到已知下界，`converged` 表示满足局部收敛条件或可选方案只有一种。`fit gd` 尝试缩小步长后仍无法继续时，可能返回 `stalled`。

- `--budget N`（`-b`）限制评估次数，默认 10,000，允许 1 至 1,000,000。
- `--seed N`（`-s`）指定无符号 64 位种子，默认 0。`2opt`、`nm`、`pattern`、`gd`、`adam` 和 `golden` 不使用随机数。
- `--polish` 给第二阶段预留总预算的五分之一，向下取整，最多 500 次。总预算至少为 5。`fit` 从第一阶段的最佳点继续做单纯形搜索，`route` 从最佳路线继续做 2-opt。已经选择 `fit nm` 或 `route 2opt` 时不能再加此选项。`--stats` 给出两阶段合计次数和最后一阶段的停止原因。

例如，下面这条命令给遗传算法 10 次评估机会，再给 2-opt 预留 2 次。两阶段合计用完 12 次，最好的路线在第 4 次评估时就已找到。

```sh
cpx run --frozen -- route ga --budget 12 --polish --stats 0:0 3:4 3:0 0:4
```

```text
length=14.0000 route 0 2 1 3 0
seed=0 evaluations=12 best_at=4 stop=budget
```

比较方法时，保持输入和预算一致，再换几个种子复测。这些方法不保证找到全局最优解。不同平台的浮点运算也可能改变搜索路径。

## Wasm 和离线使用

项目锁定了 9 组主机与目标组合。两种 Wasm 环境都使用发布配置，需要相应的 WASI SDK。

```sh
cpx run --env-name portable --frozen -- route ga 0:0 3:4 3:0 0:4
cpx run --env-name parallel --frozen -- route ga 0:0 3:4 3:0 0:4
```

本地交付包 `cpx-optlab-3.0.0-dev.19.zip` 包含工程、依赖镜像和五个目标的成品。从解压后的 `cpx-optlab/` 目录可按平台运行 `windows-gnu/optlab.exe`、`windows-msvc/optlab.exe` 或 `linux-gnu/bin/optlab`。让同一版本的 `cpx-vm` 运行 Wasm 成品，或进入 `project/` 用镜像重建工程。

```sh
cpx-vm wasm32-wasip1/optlab.wasm -- balance ga 8 7 6 5 4
cd project
cpx run --frozen --registry-dir ../optlab-deps.zip -- balance ga 8 7 6 5 4
```

依赖镜像包含 `optimize`、`autodiff`、`args` 和 `core` 四个包。离线重建还需备好相应的编译工具链。
