# algolab 命令行示例

用 [`cpx/algorithms 0.3.0`](../../ports/PRACTICAL.md) 处理排期、清单、数据窗口和连接记录。示例采用 C++17，参数由 `cpx/args` 解析。实现见 [src/main.cpp](src/main.cpp)。

## 先运行一次

使用 cpx 3.0.0-dev.16，在 `examples/algolab` 目录运行

```sh
cpx run --frozen -- rooms 1:4 2:5 4:7 7:9
```

得到 `rooms=2 ids 0 1 0 0`。四场会议至少需要两间房。第 1 场在时刻 4 结束，第 3 场可以立即复用房间 0。直接运行 `cpx run --frozen` 也会使用这组数据。

所有编号从 0 开始，区间左闭右开。`cpx run --frozen --` 后面是示例程序的参数。遇到以减号开头的值，在这些值之前再写一个 `--`。含空格或逗号的参数建议用双引号包起来。

## 试用八个命令

| 命令参数 | 用途 | 输出 |
| --- | --- | --- |
| `rooms 1:4 2:5 4:7 7:9` | 求最少房间数，按原顺序列出房间编号 | `rooms=2 ids 0 1 0 0` |
| `gap 0:20 3 0:4 6:9 12:15` | 在给定范围内避开占用时段，找长度为 3 的最早空档 | `start=9` |
| `plan "3,2,5,1" 0:2 1:2 2:3:2` | 计算总工期、关键路径和每个任务可推迟的时间 | `finish=11 chain 0 2 3` 和 `slack 0 1 0 0` |
| `window 8 -- 2 -3 4 2 7` | 找到和至少为 8 的最短非空区间 | `[3,5)` |
| `move 1:3 2 A B C D` | 剪下 `B C`，移到剩余序列的位置 2 | `items A D B C` |
| `diff 2 开发 发布 开发 测试 发布` | 对比两份词条清单，前 2 个词条属于旧版 | 逐行输出 `= 开发`、`+ 测试`、`= 发布` |
| `rect 0110 1111 0111` | 在等宽的 0、1 矩阵中找全为 1 的最大矩形 | `area=6 rows=[0,3) cols=[1,3)` |
| `links 4 add:0:1 ask:0:2 add:1:2 size:0 count del:1:0 ask:0:2` | 回放连接记录，查询连通性、组大小和组数 | `answers 0 3 2 0` |

**排期。** `plan` 的第一个参数按任务编号列出时长，后续每项为 `前置任务:后继任务[:等待时间]`。例中任务 2 要等任务 0 和 1 都结束才能开始。任务 2 结束后再等 2 个单位才开始任务 3。默认资源充足，所有时长和等待时间均须非负。

**清单。** `move` 的插入位置按剪下选区后的序列计算，允许插到末尾。`diff` 把每个命令行参数当作一个词条，`=`、`-`、`+` 分别表示保留、删除、新增。要把“开发 环境”作为一个词条，可运行 `cpx run --frozen -- diff 2 "开发 环境" 发布 "开发 环境" 测试 发布`。

**连接。** `links N` 接受 `add:U:V`、`del:U:V`、`ask:U:V`、`size:U` 和 `count`，至少要有一次查询。顶点数 N 在示例程序中限为 1,000,000。无向边重复加入几次就要移除几次，顺序颠倒仍指同一条边。`ask` 的 1 和 0 分别表示连通和不连通。

程序成功返回 0。无解、依赖成环、删除不存在的边或超限时返回 1。参数格式或下标错误时返回 2 并显示用法。

## 复用或升级

只用排期时，在自己的工程运行 `cpx add cpx/schedule --offline` 并包含 `<cpx/schedule.hpp>`。本示例继续锁定 `algorithms 0.3.0`，包含 33 个子库。需要优化算法或自动求导时，可单独添加 [`cpx/optimize`](../../ports/OPTIMIZE.md) 或 [`cpx/autodiff`](../../ports/AUTODIFF.md)，也可按[安装与升级说明](../../ports/PRACTICAL.md)将整包升级到 0.6.0。

## 原生和 Wasm 交付

[cpx.toml](cpx.toml) 和 [cpx.lock](cpx.lock) 覆盖三个原生组合、两端互相交叉编译，以及 Windows 和 Linux 各自的两种 Wasm 组合。准备好 [WASI SDK](../../docs/wasm.md#quick-start) 后可切换目标。

```sh
cpx run --env-name portable --frozen -- gap 0:20 3 0:4 6:9 12:15
cpx run --env-name parallel --frozen -- gap 0:20 3 0:4 6:9 12:15
cpx build --release --bundle --sbom --frozen
cpx export --offline-mirror ../algolab-deps.zip --frozen
```

本地分发包 `cpx-algolab-3.0.0-dev.16.zip` 包含工程、离线依赖镜像和五个目标的成品。解压后进入 `cpx-algolab/`，按平台运行下列命令之一。

| 目标 | 命令 |
| --- | --- |
| Windows GNU | `.\windows-gnu\algolab.exe rooms 1:4 2:5 4:7 7:9` |
| Windows MSVC | `.\windows-msvc\algolab.exe rooms 1:4 2:5 4:7 7:9` |
| Linux GNU | `./linux-gnu/bin/algolab rooms 1:4 2:5 4:7 7:9` |
| Wasm 单线程 | `cpx-vm wasm32-wasip1/algolab.wasm -- rooms 1:4 2:5 4:7 7:9` |
| Wasm 多线程 | `cpx-vm wasm32-wasip1-threads/algolab.wasm -- rooms 1:4 2:5 4:7 7:9` |

进入解压后的 `project/` 可用 `cpx run --frozen --registry-dir ../algolab-deps.zip -- rooms 1:4 2:5 4:7 7:9` 离线重建。工具链和 `cpx-vm` 由对应平台的 cpx 开发版提供。分发成品时，请保留目标目录中的许可证、`bundle.json`、SPDX 清单和 Wasm 配套文件。
