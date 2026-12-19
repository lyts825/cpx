# optlab

用同一组输入比较不同的优化方法。这个 C++17 示例用 [`cpx/optimize`](../../ports/OPTIMIZE.md) 搜索方案，用 `cpx/args` 读取命令行。

## 先试一次

在本目录用 cpx 3.0.0-dev.17 运行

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
| `route ants 0:0 3:0 3:4 0:4` | 蚁群算法 | `length=14.0000 route 0 1 2 3 0` |
| `route ga 0:0 3:4 3:0 0:4` | 排列遗传算法 | `length=14.0000 route 0 2 1 3 0` |
| `route sa 0:0 3:4 3:0 0:4` | 模拟退火，每次反转一段路线 | `length=14.0000 route 0 2 1 3 0` |
| `fit ga 10 --polish 0:1 1:3 2:5` | 实数遗传算法，再做局部搜索 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit sa 10 --polish 0:1 1:3 2:5` | 模拟退火，再做局部搜索 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit de 10 0:1 1:3 2:5` | 差分进化 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit pso 10 -- -1:-1 0:1 1:3` | 粒子群 | `slope=2.0000 intercept=1.0000 mse=0.0000` |
| `fit nm 10 0:1 1:3 2:5` | Nelder–Mead 单纯形法 | `slope=2.0000 intercept=1.0000 mse=0.0000` |

- **分配任务**。`balance` 接受 1 至 256 个正整数，每个不超过 4,294,967,295。目标是让两台机器的负载差尽量小。`first` 列出与任务 0 同组的任务编号。
- **规划闭环路线**。`route` 接受 2 至 64 个 `x:y` 坐标。每个站点只输入一次。程序按欧氏距离计费，输出从站点 0 出发、经过每个站点后回到 0 的路线。反向走费用相同时，程序让编号较小的相邻站点排在前面。
- **拟合直线**。`fit` 后面依次给出算法、正数上限 L 和 2 至 256 个 `x:y` 样本。程序拟合 y = ax + b，让均方误差 `mse` 尽量小。斜率 a 和截距 b 都从 0 开始，搜索范围均为 [−L, L]。输出保留四位小数，`0.0000` 也可能是舍入结果。

坐标、样本值和 L 支持有限十进制数和科学计数法。运行 `cpx run --frozen -- --help` 查看语法。参数错误返回退出码 2，超出数值范围或工作量上限返回 1。

## 控制搜索成本

```sh
cpx run --frozen -- balance ga --budget 1 --seed 73 --stats 8 7
```

```text
loads=15,0 first 0 1
seed=73 evaluations=1 best_at=1 stop=budget
```

只有一次评估机会，程序检查完初始分组就停止了。`evaluations` 表示实际评估次数，`best_at` 是首次找到最佳方案的评估序号。`stop=budget` 表示预算用尽，`target` 表示达到已知下界，`converged` 表示满足局部收敛条件或路线只有一种。

- `--budget N`（`-b`）限制评估次数，默认 10,000，允许 1 至 1,000,000。
- `--seed N`（`-s`）指定无符号 64 位种子，默认 0。单纯形法不使用随机数。
- `--polish` 只用于 `fit` 的 `ga`、`sa`、`de` 和 `pso`，总预算至少为 5。从预算中留出五分之一（向下取整，最多 500 次），由单纯形法从第一阶段的最佳点继续搜索。`--stats` 给出两阶段合计次数和最后一阶段的停止原因。

比较方法时，保持输入和预算一致，再换几个种子复测。这些方法不保证找到全局最优解。不同平台的浮点运算也可能改变搜索路径。

## Wasm 和离线使用

项目锁定了 9 组主机与目标组合。两种 Wasm 环境都使用发布配置，需要相应的 WASI SDK。

```sh
cpx run --env-name portable --frozen -- route ga 0:0 3:4 3:0 0:4
cpx run --env-name parallel --frozen -- route ga 0:0 3:4 3:0 0:4
```

本地交付包 `cpx-optlab-3.0.0-dev.17.zip` 包含工程、依赖镜像和五个目标的成品。从解压后的 `cpx-optlab/` 目录可按平台运行 `windows-gnu/optlab.exe`、`windows-msvc/optlab.exe` 或 `linux-gnu/bin/optlab`。让同一版本的 `cpx-vm` 运行 Wasm 成品，或进入 `project/` 用镜像重建工程。

```sh
cpx-vm wasm32-wasip1/optlab.wasm -- balance ga 8 7 6 5 4
cd project
cpx run --frozen --registry-dir ../optlab-deps.zip -- balance ga 8 7 6 5 4
```

依赖镜像包含 `optimize`、`args` 和 `core` 三个包。离线重建还需备好相应的编译工具链。
