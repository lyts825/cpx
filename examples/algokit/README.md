# 用 algokit 做统计、任务分配、路径规划和文本检索

[全部示例](../../README.md#libraries) · [工程清单](cpx.toml) · [源代码](src/main.cpp)

在本目录运行 `cpx run --frozen`。示例使用 cpx 3.0.0-dev.15 和 C++17，原生构建只需本机的 cpx。程序默认分析六个整数。

```text
count=6 distinct=6 sum=13 mean=2.16667
best=[0,6) sum=13
top 7 4 3
increasing -2 -1 3
```

第一行是元素数、不同值的数量、总和和均值。第二行给出和最大的非空连续区间，下标从 0 开始，右端不计入。后两行是最大的三个数和一条最长严格递增子序列。

[入口代码](src/main.cpp)使用 [`cpx/algorithms`](../../ports/ALGORITHMS.md) 和 `cpx/args`。所有子命令都直接读取参数，无需创建输入文件。下列命令可在 PowerShell 和 Bash 中运行。

## 使用自己的数据

### 序列统计

```sh
cpx run --frozen -- series -- -7 -1 -1 -2
```

第一个 `--` 把后续参数传给程序，第二个让参数解析器把负数作为数据。输入为十进制有符号 64 位整数。这个例子的最大连续和为 −1，选中 `[1,2)`。总和和连续和使用整数，均值使用浮点数。

### 最短路线

```sh
cpx run --frozen -- route A D A:B:3 B:D:4 A:D:9
```

`route` 后依次是起点、终点和若干条 `起点:终点:代价`。每条边只允许沿给出的方向行进。节点名非空，不含半角冒号，代价是非负整数。输出 `cost=7 path A B D`，表示经 B 中转比直达少花 2。

### 多模式检索

```sh
cpx run --frozen -- find "算法和算法" "算法" "法"
```

第一个参数为文本，后面每项是一个非空模式。匹配包含重叠位置，`byte` 是 UTF-8 的起始字节偏移。

```text
hits=4
byte=0 pattern=算法
byte=3 pattern=法
byte=9 pattern=算法
byte=12 pattern=法
```

### 平面凸包

```sh
cpx run --frozen -- hull 0:0 4:0 1:1 4:3 0:3
```

每个点写成 `X:Y`，两个坐标都在 32 位有符号整数范围内。负坐标可在 `hull` 后先加 `--`。输出 `area=12 hull 0:0 4:0 4:3 0:3`。点 `1:1` 在内部，未列入边界。

### 整数分解

```sh
cpx run --frozen -- factor 360
```

输出 `360 = 2^3 * 3^2 * 5`。输入为 64 位无符号正整数。示例使用库默认的试除上限，详见[整数与数论](../../ports/ALGORITHMS.md#number)。

### 滚动中位数

```sh
cpx run --frozen -- median 3 1 9 2 7 4
cpx run --frozen -- median 2 -- -3 -1 5 5
```

第一个数是窗口宽度，每次向右移动一项。第一个例子输出 `median 2 7 4`。宽度为偶数时输出两个中间值，第二个例子的结果为 `median -3:-1 -1:5 5:5`。宽度至少为 1，不能超过输入项数。

### 按成本分配任务

```sh
cpx run --frozen -- assign "4,1,3" "2,0,5" "3,2,2"
```

每个参数是一名人员完成各项任务的成本，用英文逗号分隔。每行选一列，每列最多选一次。输出 `cost=5 columns 1 0 2`，表示三个人依次选择编号为 1、0、2 的任务，总成本最低，为 5。负成本可在 `assign` 后先加 `--`。

### 寻找最近的点

```sh
cpx run --frozen -- nearest 0:0 2 4:1 2:0 0:2
```

先给查询点和希望返回的点数，再给候选点。程序按欧氏距离从小到大输出候选点的下标，等距时按输入顺序排列。这里输出 `indices 1 2`。点数必须为正，超过候选点总数时返回全部候选点。

### 用一组数凑出目标值

```sh
cpx run --frozen -- subset 74 3 6 9 65
```

开头的 74 是目标值，后面每项都是最多用一次的非负整数。因为 9 + 65 = 74，输出 `yes`。无法凑出时输出 `no`，程序仍正常结束。目标值上限为 10,000,000。

### 按通行成本在网格中寻路

```sh
cpx run --frozen -- grid "S9G" "..."
```

每个参数是一行，所有行等长。`S` 和 `G` 分别是唯一的起点和终点。`#` 表示障碍，`.` 和端点的进入成本为 1，数字表示相应成本。只允许上下左右移动，起点免费。这里输出 `cost=4 path 0:0 1:0 1:1 1:2 0:2`。路径按 `行:列` 记录，绕经第二行可以避开成本为 9 的格子。

以上五个命令对应的 C++ 接口见[扩展算法与数据结构](../../ports/ADVANCED.md)。

## 退出码

应用正常结束返回 0。找不到路线、任务列数不足、计算溢出或超过工作量上限时返回 1。参数格式错误时返回 2 并显示用法。

## 使用离线示例包

本地交付文件名为 `cpx-algokit-3.0.0-dev.15.zip`。解压后，`project/` 是可以直接编译的工程，`algokit-deps.zip` 包含锁定的依赖。进入 `project/` 后可用 `cpx run --frozen --registry-dir ../algokit-deps.zip -- factor 360` 重建运行。工具链和虚拟机由对应平台的 cpx 开发版提供。

在解压目录也可直接使用成品。Windows 运行 `.\windows-gnu\algokit.exe factor 360` 或 `.\windows-msvc\algokit.exe factor 360`。Linux 运行 `./linux-gnu/bin/algokit factor 360`。安装了 cpx-vm 后，可运行 `cpx-vm wasm32-wasip1/algokit.wasm -- factor 360` 或 `cpx-vm wasm32-wasip1-threads/algokit.wasm -- factor 360`。

## 切换目标与离线分发

[cpx.toml](cpx.toml) 和 [cpx.lock](cpx.lock) 覆盖三个原生组合、Windows 与 Linux 双向交叉编译，以及两个主机各自的两种 Wasm 组合。准备好[对应的 WASI SDK](../../docs/wasm.md#quick-start)后，可以用同一份输入比较两种 Wasm 结果。

```sh
cpx run --env-name portable --frozen -- factor 360
cpx run --env-name parallel --frozen -- factor 360
```

下面三条命令分别生成原生分发目录、单线程 Wasm 分发目录和离线依赖镜像。

```sh
cpx build --release --bundle --sbom --frozen
cpx build --env-name portable --bundle --sbom --frozen
cpx export --offline-mirror ../algokit-deps.zip --frozen
```

在 `.cpx/dist/<目标>/release/algokit/` 中查看 `bundle.json` 的 `entry` 字段。分发时保留整个目录，包括许可证、SPDX 清单以及 Wasm 配套的 JSON 文件。只需复用单项算法时，参照[按任务选库](../../ports/ALGORITHMS.md)安装相应子库。
