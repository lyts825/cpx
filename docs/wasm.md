# Wasm 构建与运行

[cpx 首页](../README.md) · [命令速查](commands.md) · [故障排查](commands.md#troubleshooting)

只运行现成的 `.wasm` 时，准备本机的 `cpx-vm` 和应用分发目录即可。要从 C/C++ 源码构建 Wasm，另需完整版 `cpx` 或[已配好工具链的轻量版](toolchains.md#cross-compilation)，以及对应主机的 WASI SDK。

[构建与运行](#quick-start) · [在另一台机器运行](#distribution) · [执行引擎](#engines) · [多线程](#threads) · [多目标](#multiple-targets) · [权限与限制](#permissions) · [SQLite](#sqlite-storage)

<a id="quick-start"></a>

## 用同一份源码运行原生程序和 Wasm

下文用 `cpx` 和 `cpx-vm` 指代加入 `PATH` 的本机程序。离线构建时，把表中的 SDK 归档原样放在 `cpx` 旁边，或把 `CPX_WASI_SDK` 设为该归档的完整路径。

| 构建主机 | WASI SDK 归档 | 独立运行器 |
| --- | --- | --- |
| Windows x64 | `wasi-sdk-35.0-x86_64-windows.tar.gz` | `cpx-vm-windows-amd64.exe` |
| Linux x86_64 | `wasi-sdk-35.0-x86_64-linux.tar.gz` | `cpx-vm-linux-amd64` |

使用下列命令离线准备依赖。如果本机还没有 SDK 且允许联网，把最后一行换成 `cpx fetch --all-targets --locked`。

```sh
cpx init guide --portable
cd guide
cpx add cpx/fmt --offline
cpx fetch --all-targets --frozen
```

将 `src/main.cpp` 替换为以下代码。

```cpp
#include <fmt/format.h>
int main() {
    fmt::print("answer={}\n", 6 * 7);
}
```

```sh
cpx run --env-name ci --frozen
cpx test --env-name ci --frozen
cpx run --env-name portable --frozen
cpx test --env-name portable --frozen
cpx build --env-name portable --frozen --bundle --sbom
```

两个 `run` 都输出 `answer=42`。`ci` 生成当前系统的原生程序，`portable` 生成 WASI Preview 1 命令行模块。模板为主程序和测试各声明两条原生组合和两条 Wasm 组合，锁中共八个解。新增依赖必须支持实际用到的目标，按目标添加依赖可用 `cpx add zlib --when os=linux`。

<a id="distribution"></a>

## 在另一台机器运行

将 `.cpx/dist/wasm32-wasip1/release/guide/` 整个目录复制到另一台受支持的机器，进入该目录。保留 `guide.wasm.json`、许可文件和物料清单。接收端可以使用以下命令。

```sh
cpx-vm --inspect guide.wasm
cpx-vm guide.wasm
```

装有完整管理器时也可用 `cpx run ./guide.wasm -- 参数`。独立运行器保留模块的退出状态。通过 `cpx run` 运行的应用失败时，管理器返回 5，`--diagnostic-format json` 中的 `child_exit` 记录子程序状态。

<a id="engines"></a>

## 选择 Wasm 执行引擎

`cpx-vm`、`cpx run` 和 `cpx test` 默认使用 `--engine auto`。切换引擎无需更新锁文件、重新链接或修改 `.wasm.json`。

| 模式 | 适用场景 |
| --- | --- |
| `auto` | 运行器根据代码段大小、参数、剩余时间和输入规模选择引擎。多线程模块始终使用编译器 |
| `interpreter` | 单线程短任务，或宿主内存有限时。省去生成机器码的开销 |
| `compiler` | 计算密集、批量处理或多线程任务。启动时生成机器码，编译阶段可能增加宿主 CPU 和内存用量 |

在工程根目录试用以下两条命令。

```sh
cpx run --env-name portable --frozen --engine compiler
cpx test --env-name portable --frozen --engine auto --jobs 3
```

拿到现成的 `guide.wasm` 后，在分发目录运行解释器。

```sh
cpx-vm --engine interpreter guide.wasm
```

自动选择只做估算。对于需要读文件的单线程应用，运行器可能查看首个已授权只读目录中至多 8 个条目的属性。估算时不读取文件内容，不跟随符号链接，也不递归。目录中有无关大文件时，可以手动指定引擎。详见[选择规则](../DESIGN.md#wasm-execution)和[本机实测](../PROJECT_STATUS.md)。

编译器需要支持 SSE4.1 的 x86-64 处理器和可执行内存。编译器不可用时，单线程 `auto` 可在启动前回退到解释器。强制编译或运行多线程模块时会报告 `TARGET_UNSUPPORTED`。应用开始执行后，运行器不会切换引擎重试。`--inspect` 始终只校验模块。

<a id="threads"></a>

## 多线程 Wasm

使用 `--threads` 创建线程项目。它会启用可移植模板，把 `portable` 环境的目标设为 `wasm32-wasip1-threads`。运行下面的命令前，按[跨系统运行](#quick-start)准备本机 WASI SDK。

```sh
cpx init thread-demo --threads
cd thread-demo
cpx lock --offline
cpx run --env-name portable --frozen --max-threads 3
cpx test --env-name portable --frozen --max-threads 3
cpx build --env-name portable --frozen --bundle --sbom
```

默认 C++ 模板用两个 `std::thread` 分别向同一个原子变量加 20 和 22。主线程等待两者结束，输出 `Hello from thread-demo! answer=42`。该示例需要 C++11 或更新标准。C 项目可用 `cpx init thread-c --c --threads` 生成 `pthread_create` 和 `pthread_join` 示例。两个项目都能用 `cpx run --env-name ci --frozen` 运行原生版本。

把 `.cpx/dist/wasm32-wasip1-threads/release/thread-demo/` 整个目录复制到接收端，进入目录后执行以下命令。`--inspect` 显示线程入口 `wasi_thread_start` 和共享内存的最小、最大页数。

```sh
cpx-vm --inspect thread-demo.wasm
cpx-vm --max-threads 3 thread-demo.wasm
```

**线程上限包含主线程。** `cpx run`、`cpx test` 和 `cpx-vm` 都接受 `--max-threads N`，默认 16，范围为 1 至 64。设为 1 时不能创建工作线程。`cpx test` 对每个测试程序分别计数，`--jobs` 控制并行任务数。管理员可在 `CPX_WASI_POLICY` 指向的 JSON 文件中设置 `{"format":1,"max_threads":4,"allow":{}}`，实际额度取命令值与策略上限中的较小值。此示例同时禁止额外目录和环境变量授权。

额度用尽时，`pthread_create` 返回 `EAGAIN`。当前构建关闭了 C++ 异常，`std::thread` 构造失败可能直接终止程序，运行器会报告 `WASI_RESOURCE_LIMIT`。所有线程共享应用的 64 MiB 线性内存、文件描述符、权限和输出额度。运行多线程模块需要支持 SSE4.1 的 x86-64 处理器，宿主须允许进程映射可执行内存。

<a id="multiple-targets"></a>

## 已有项目同时保留两种 Wasm 目标

对使用 `--portable` 创建的格式 2 工程，保留原有 `portable` 环境，在 `[workspace]` 的 `resolve-targets` 数组中追加下面两行。

```toml
  { host = "x86_64-w64-windows-gnu", target = "wasm32-wasip1-threads" },
  { host = "x86_64-unknown-linux-gnu", target = "wasm32-wasip1-threads" },
```

在根清单中另加一个命名环境。

```toml
[environments.parallel]
extends = "ci"
target = "wasm32-wasip1-threads"
prebuilt = "never"
```

用 `cpx lock --offline` 解析新增的组合，核对并保留 `cpx.lock` 的变化。之后可分别执行 `cpx run --env-name portable --frozen` 和 `cpx run --env-name parallel --frozen`。两种目标使用各自的库和构建目录。同一份源码兼容两种目标时，可用 `#if defined(__wasm_atomics__)` 包围依赖 Wasm 原子指令的代码。只传 `--portable` 仍会生成单线程 Wasm 项目。

<a id="permissions"></a>

## Wasm 适用范围和权限

两种 Wasm 目标都使用静态链接和 32 位指针，构建命令行程序时关闭 C++ 异常和 RTTI。原生动态库、预编译原生对象和依赖系统图形界面的程序不能直接搬入。默认执行时限为 30 秒，可用 `--timeout` 调整至最多 1 小时。模块上限 16 MiB，线性内存最多 64 MiB，标准输出和标准错误共用 16 MiB 额度。

应用默认可用参数、标准流、时钟和随机数。运行器不提供网络或子进程接口。宿主目录和环境变量默认不可见。要让程序读取输入、写入结果或维护数据库，先在对应的 `[[targets]]` 下声明需要的权限。

```toml
[targets.wasi.required]
read = ["data"]

[targets.wasi.optional]
write = ["out"]
manage = ["store"]
env = ["APP_MODE"]
```

运行器按应用声明、命令行授权和本机策略的交集授予权限。宿主目录必须已经存在。应用只能看到映射名，例如 `/data`。同一个目录名只能声明一次，大小写不同也视为重复。运行器会拒绝未声明的授权，缺少必需权限时拒绝启动。裸模块不能申请额外权限。

| 清单中的目录权限 | 运行时选项 | 允许的操作 |
| --- | --- | --- |
| `read` | `--allow-dir data=./input` | 读文件、查询属性、列目录 |
| `write` | `--allow-write-dir out=./results` | 还可创建目录、创建或改写文件、截断和同步文件。不能重命名或删除 |
| `manage` | `--allow-manage-dir store=./db` | 还可在同一挂载内重命名、更新访问和修改时间、删除文件和空目录 |

`manage` 允许替换已有文件，应用也可以逐项删除目录中的内容。请只授权专用目录。运行器拒绝跨挂载重命名和移除挂载根目录，不提供创建链接的接口。`--allow-env APP_MODE` 只传递已声明的同名环境变量。

重新构建后，可通过独立运行器映射输入和输出目录。有完整管理器时，`cpx run` 和 `cpx test` 接受相同的授权选项。运行测试时，权限须与各测试目标的声明匹配。

```sh
cpx-vm --allow-dir data=./input --allow-write-dir out=./results guide.wasm
cpx run ./guide.wasm --allow-dir data=./input --allow-manage-dir store=./db
```

将 `CPX_WASI_POLICY` 指向本机 JSON 文件即可收紧权限。例如 `{"format":1,"allow":{"read":["data"],"manage":["store"]}}` 只允许命令行授予这两项权限。旧策略未列出 `manage` 时，应用不能取得管理权限。运行器会核对模块摘要、导入和资源要求。描述文件与模块同时来自第三方时，仍须通过可信渠道验证发行者。

<a id="sqlite-storage"></a>

## 用 SQLite 保存数据

[记账示例](../examples/ledger/README.md)包含两种 Wasm 目标及原生目标，演示写入、读快照和导出压缩 JSON。准备好当前系统的 WASI SDK 后，从仓库根目录运行以下命令。

```sh
cd examples/ledger
cpx fetch --all-targets --frozen
cpx run --env-name portable --frozen
mkdir data
cpx run --env-name parallel --frozen --allow-manage-dir store=./data -- add 20 茶
cpx run --env-name parallel --frozen --allow-manage-dir store=./data -- add 22 面包
```

第一条 `run` 只使用内存。后两次调用先后写入 `data/ledger.db`，从空目录开始时最后一次输出 `count=2 total=42`。磁盘数据库需要清理事务日志和锁文件，请使用 `manage`。只读查询可使用已关闭且不再变化的独立快照，详见[配方限制](../ports/README.md#wasm-limits)。
