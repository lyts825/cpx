# cpx Team

cpx 为 C 和 C++ 项目管理依赖、构建、测试和运行。默认发行程序内含原生工具链和可离线使用的 `cpx` 注册表快照。新项目可以直接执行 `cpx add spdlog`，由求解器加入 fmt。也可以指定[其他来源](#online-registry)。

当前 Team 开发版为 **3.0.0-team.1**，支持 Windows x64 和 Linux x86_64。Windows 默认使用 LLVM-MinGW 和 UCRT，Linux 默认使用 Zig 的 Clang 驱动和 glibc。两端都可[搜索并绑定本机编译器](#使用本机已有的编译器)。默认工程沿用格式 1。命名环境使用格式 2，生成的 `cpx.lock` 仍为格式 2。

[原生入门](#构建第一个工程) · [应用库](#使用-cpx-应用库) · [工时周报](examples/worklog/README.md) · [设置管理](examples/settings/README.md) · [生成器](examples/versiongen/README.md) · [跨系统运行](#用同一份源码运行原生程序和-wasm) · [多线程 Wasm](#多线程-wasm) · [SQLite 示例](examples/ledger/README.md) · [通用项目环境](#虚拟环境) · [配方与支持范围](ports/README.md) · [构建与发行](#从源码重建发行文件) · [版本记录](CHANGELOG.md)

[编译器检查与修复](#自动配置编译器) · [固定工具链版本](#固定工具链版本) · [轻量版与交叉编译](#轻量版与交叉编译) · [编译耗时与本机服务](#编译耗时与本机服务) · [Team 共享编译缓存](#team-共享编译缓存)

使用 `cpx version --json` 核对版本。`team` 分支的 `edition` 为 `team`，使用 `v3.0.0-team.*` 标签。[个人版](https://github.com/lyts825/cpx/tree/main) 由 `main` 分支维护，`edition` 为 `personal`。两个版本可以放在不同目录运行，也可以把 Team 程序命名为 `cpx-team`，将下文示例中的 `cpx` 换成该名称。轻量程序需能找到匹配的工具链包。

Team 使用用户缓存目录下的 `cpx-team`，用户配置也单独位于 `cpx-team`。各版共用工程清单与锁文件格式。若显式指定 `CPX_CACHE_DIR` 或 `--cache-dir`，请为两个版本分配不同目录。

## 构建第一个工程

Windows 在存放发行文件的目录中打开 PowerShell。下列命令使用同一个单文件，可直接粘贴。

```powershell
$cpx = (Resolve-Path .\cpx-windows-amd64.exe).Path
& $cpx init hello
Set-Location hello
& $cpx run
```

最后一条命令输出 `Hello from hello!`。热缓存再次运行 `cpx run` 时默认静默直接启动程序，不输出多余构建进度。可继续执行 `& $cpx test` 运行模板中的测试。如要试用静态库模板，从上级目录执行 `& $cpx init greeter --lib`，进入 `greeter` 后运行 `& $cpx test`。生成的工程模板默认使用 `src/**/*.cpp` 和 `tests/**/*.cpp` 递归 glob，在 `src/` 下新增源文件无需手动修改 `cpx.toml`。

Linux 在存放发行文件的目录执行以下命令。

```sh
chmod +x ./cpx-linux-amd64
cpx="$PWD/cpx-linux-amd64"
"$cpx" init hello
cd hello
"$cpx" run
```

首次运行时，`run` 会解析依赖，在构建成功后提交 `cpx.lock`，自动维护 `.cpx/ide/compile_commands.json`，然后启动程序。默认模板为 Windows 和 Linux 各生成一个程序目标和一个测试目标，锁文件共记录四个解。将源码、`cpx.toml`、`cpx.lock` 和可选的 `cpx-toolchain.toml` 复制到另一受支持平台后，可用本机的 `cpx run --locked --offline` 或 `cpx run --frozen` 重放有效的锁。

cpx 可用 `--locked` 或 `--frozen` 重放格式 1 的锁文件，保留文件的原始字节。要主动升级到格式 2，运行 `cpx lock`。仍需使用 0.5.0 或旧版 cpx 时，请保留对应工程的格式 1 锁文件。

## 使用 cpx 应用库

进入工程目录，按需安装。下列命令分别添加错误处理库、数据处理库，以及配置、SQLite 存储和诊断输出库。

```sh
cpx add cpx/fault --offline
cpx add cpx/table cpx/date cpx/decimal --offline
cpx add cpx/config cpx/store cpx/diag --offline
```

| 用途 | 库 | 从这里开始 |
| --- | --- | --- |
| 声明错误类型、传播原因、按错误码恢复和捕获原生 C++ 异常 | `fault` | [错误处理指南](ports/FAULT.md) · [结算示例](examples/checkout/README.md) |
| 筛选文件、合并项目名、按周汇总 CSV 和 TSV | `args`、`glob`、`text`、`date`、`decimal`、`table` | [工时周报](examples/worklog/README.md) |
| 转换 Base64、十六进制和 URL 参数 | `codec` | [日常工具库](ports/DAILY.md#转换编码) |
| 查询应用信息、访问目录、并行循环和读取内嵌资源 | `app`、`fs`、`task`、`embed` | [单词统计](examples/wordcount/README.md) |
| 读取配置、保存设置、输出文本或 JSON 诊断 | `config`、`store`、`diag` | [设置管理](examples/settings/README.md) |
| 从构建动作声明的输入生成头文件 | `gen` | [版本号生成器](examples/versiongen/README.md) |
| 检查依赖路径、预览锁文件变化、打包和跨环境比对 | `project`、`test` | [宿主脚本接口](ports/LIBRARIES.md#宿主脚本) |

在仓库根目录运行以下命令，可用两份示例数据生成周报。七个库各自的单文件用法见[日常工具库](ports/DAILY.md)。

```sh
cd examples/worklog
cpx run --frozen -- --week 2026-12-09 --format csv
```

C++ 接口要求 C++17。`app`、`fs`、`task`、`embed`、`diag`、`fault` 和 `gen` 还提供同名 C 头文件。构建时，cpx 为程序或测试生成应用信息、Wasm 目录声明及资源索引。资源表 `[targets.assets]` 将数据嵌入程序，原有 `assets = [...]` 仍将文件复制到分发目录。

`project` 和 `test` 只在宿主上运行。需要构建 Wasm 的项目可将这两个依赖写进单文件脚本，参见 [release.cpp](examples/settings/release.cpp)。应用本身只依赖适用于目标平台的库。

## 用同一份源码运行原生程序和 Wasm

下面的命令假定已将本机程序命名为 `cpx` 和 `cpx-vm` 并放入 `PATH`。构建可移植目标时，先把本机的 `wasi-sdk-35.0-x86_64-windows.tar.gz` 或 `wasi-sdk-35.0-x86_64-linux.tar.gz` 放到 `cpx` 同目录，也可以把 `CPX_WASI_SDK` 设为该归档的完整路径。联网时，`cpx fetch` 可以下载缺失的 SDK。只执行现成模块时只需本机运行器和应用文件。

```sh
cpx init guide --portable
cd guide
cpx add fmt
cpx fetch --all-targets --locked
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

将 `.cpx/dist/wasm32-wasip1/release/guide/` 整个目录复制到另一台受支持的机器，进入该目录。保留 `guide.wasm.json`、许可文件和物料清单。接收端可以使用以下命令。

```sh
cpx-vm --inspect guide.wasm
cpx-vm guide.wasm
```

装有完整管理器时也可用 `cpx run ./guide.wasm -- 参数`。独立运行器保留模块的退出状态。通过 `cpx run` 运行的应用失败时，管理器返回 5，`--diagnostic-format json` 中的 `child_exit` 记录子程序状态。

### 选择 Wasm 执行引擎

`cpx-vm`、`cpx run` 和 `cpx test` 默认使用 `--engine auto`。原有命令可以直接运行。切换引擎无需更新锁文件、重新链接或修改 `.wasm.json`。

| 模式 | 适用场景 |
| --- | --- |
| `auto` | 运行器根据代码段大小、参数、剩余时间和输入规模选择引擎。多线程模块始终使用编译器 |
| `interpreter` | 单线程短任务，或宿主内存有限时。省去生成机器码的开销 |
| `compiler` | 计算密集、批量处理或多线程任务。启动时生成机器码，编译阶段可能增加宿主 CPU 和内存用量 |

在工程根目录可以分别运行前两条命令。拿到现成的 `guide.wasm` 后，在模块所在目录运行第三条命令。

```sh
cpx run --env-name portable --frozen --engine compiler
cpx test --env-name portable --frozen --engine auto --jobs 3
cpx-vm --engine interpreter guide.wasm
```

自动选择只做估算。对于需要读文件的单线程应用，运行器可能查看首个已授权只读目录中至多 8 个条目的属性。估算时不读取文件内容，不跟随符号链接，也不递归。目录中有无关大文件时，可以手动指定引擎。详见[选择规则](DESIGN.md#852-执行与退出)和[本机实测](PROJECT_STATUS.md)。

编译器需要支持 SSE4.1 的 x86-64 处理器和可执行内存。编译器不可用时，单线程 `auto` 可在启动前回退到解释器。强制编译或运行多线程模块时会报告 `TARGET_UNSUPPORTED`。应用开始执行后，运行器不会切换引擎重试。`--inspect` 始终只校验模块。

### 多线程 Wasm

使用 `--threads` 创建线程项目。它会启用可移植模板，把 `portable` 环境的目标设为 `wasm32-wasip1-threads`。运行下面的命令前，按[跨系统运行](#用同一份源码运行原生程序和-wasm)准备本机 WASI SDK。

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

#### 已有项目同时保留两种 Wasm 目标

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

### Wasm 适用范围和权限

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

### 用 SQLite 保存数据

[记账示例](examples/ledger/README.md)包含两种 Wasm 目标及原生目标，演示写入、读快照和导出压缩 JSON。准备好当前系统的 WASI SDK 后，从仓库根目录运行以下命令。

```sh
cd examples/ledger
cpx fetch --all-targets --frozen
cpx run --env-name portable --frozen
mkdir data
cpx run --env-name parallel --frozen --allow-manage-dir store=./data -- add 20 茶
cpx run --env-name parallel --frozen --allow-manage-dir store=./data -- add 22 面包
```

第一条 `run` 只使用内存。后两次调用先后写入 `data/ledger.db`，从空目录开始时最后一次输出 `count=2 total=42`。磁盘数据库需要清理事务日志和锁文件，请使用 `manage`。只读查询可使用已关闭且不再变化的独立快照，详见[配方限制](ports/README.md#wasm-库的使用限制)。

## 单文件 C/C++ 脚本模式（零样板运行）

单个 C 或 C++ 源文件可以直接运行。用可重复的 `-w` 或 `--with` 传入临时依赖，也可以在源码顶部写入 `// /// cpx` 内联元数据块。

```sh
cpx init --script hello.cpp
cpx add --script hello.cpp fmt@^12.2.0
cpx run hello.cpp
cpx run --with nlohmann-json hello.cpp -- --arg1
```

源码中的内联元数据支持简洁依赖列表和标准 `[dependencies]` 表。

```cpp
// /// cpx
// edition = "c++20"
// dependencies = [
//   "cpx/fmt@^12.2.0",
// ]
// ///

#include <fmt/format.h>

int main() {
    fmt::print("Hello from single-file cpx!\n");
}
```

脚本的合成清单、锁和产物位于全局缓存的 `scripts/<sha256(绝对路径)[:16]>/`。程序继承调用目录及标准输入输出。全命中时，cpx 静默启动程序。内联元数据还可声明 `defines`、`system-libraries`、`registries`、`mirrors` 和 `profiles`。同名的 `--with` 依赖覆盖本次运行的内联声明。

<a id="online-registry"></a>

## 下载第三方库并离线构建

默认开发版的 `cpx` 源含 25 个第三方库和 19 个 cpx 库。44 个包都提供原生配方，其中 39 个同时支持 `wasm32-wasip1` 和 `wasm32-wasip1-threads`。`asio`、`cli11`、`cpp-httplib`、`project` 和 `test` 仅提供原生配方。运行 `cpx search --target wasm32-wasip1-threads --limit 40` 查询可用库。相同名称的修订一起显示。历史 `curated` 源继续通过[旧版离线 ZIP](#使用精选依赖)读取。

在工程目录运行 `cpx add cpx/csv-parser cpx/utf8proc --offline`，即可读取 CSV 并规范化文本。图像解码和二维码生成可分别添加 `cpx/stb-image` 和 `cpx/qrcodegen`。见[头文件、接口和平台限制](ports/README.md#数据和图像处理)。

运行 `cpx add cpx/minizip-ng cpx/libyaml --offline` 添加 ZIP 和 YAML 支持。仅面向原生目标的工程还可运行 `cpx add cpx/cpp-httplib --offline` 添加 HTTP/1.1 客户端和服务端。当前配方未启用 TLS。见[ZIP、YAML 和 HTTP](ports/README.md#zip-yaml-http)。

| 操作 | 核验范围 |
| --- | --- |
| `cpx lock --check --offline` | 检查清单与锁的一致性。源码可能尚未备齐 |
| `cpx lock --dry-run --offline --json` | 解析整个工作区，报告待新增、移除或更新的依赖。保留现有锁文件和环境 |
| `cpx fetch --locked` | 按锁取件，核验本机工具链，不编译、不改锁 |
| `cpx fetch --all-targets --locked --json` | 为锁中全部组合准备依赖。`toolchains` 是已核验的本机工具链，`deferred_toolchains` 列出需在其他机器或显式目标下核验的行 |
| `cpx env check --offline` | 核对当前选择的输入、工具链及已有环境，检查可静态判断的构建限制。动态探针仍须实际构建 |
| `cpx build --frozen` | 用现有锁和本地材料构建，允许写入派生缓存和构建结果 |

显式使用 `fetch --env-name <名称>` 可核验本机 MSVC 环境。预取所有目标不安装厂商 SDK。导出注册表镜像时，另行保存编译工具、项目代码、本地依赖和补丁。

### 配置注册表并构建

先用 `cpx init hello` 创建工程并进入 `hello`。在工程根的 `cpx.toml` 末尾加上以下表。将示例地址替换为你有权使用的注册表地址，注册表名须与服务端 `config.json` 中的 `name` 一致。下面假设服务端注册表名为 `demo`，其中已有 `fmt` 配方。

```toml
[registries.demo]
kind = "sparse"
url = "https://packages.example.com/cpx"
```

可从相同的注册表查询包名、版本、配方修订、特性和支持条件。`cpx registry list` 查询包列表，指定包名时只查询对应包。项目配置写好后，在工程根运行以下命令。

```sh
cpx registry list fmt
cpx add demo/fmt
cpx build
```

`cpx add demo/fmt` 把依赖以简洁行内表写入 `[dependencies]`，更新 `cpx.lock`，并在标准错误流打印解析耗时与 `+ fmt ...` 变更 diff。可将下节的 fmt 示例写入 `src/main.cpp`，再运行 `cpx run` 检查程序输出。下载进度写到标准错误流，可用 `-q`、`--json` 或 `--diagnostic-format=json` 关闭。

### 导出 ZIP 并在空缓存中重放

在工程根目录导出锁文件中所有目标所需的配方和源码。用 `.zip` 后缀生成 ZIP，用目录名生成目录。需要下载缺少的依赖时请联网。若内置源或本地缓存已包含全部材料，可在下面的命令末尾加上 `--frozen`，断网导出并保持锁文件不变。

```sh
cpx export --offline-mirror ../hello-offline.zip
```

把工程源码、`cpx.toml`、`cpx.lock`、所用的工作区补丁或本地包，以及 ZIP 复制到离线机器。目标平台须有对应的锁定解，并使用支持这些锁字段的 cpx。假设 ZIP 放在工程上级目录，在离线机器的工程根运行以下命令。`../hello-empty-cache` 应是一个尚未使用的缓存路径。

```sh
cpx build --locked --offline --registry-dir ../hello-offline.zip --cache-dir ../hello-empty-cache
```

`cpx export --offline-mirror` 包含锁中依赖的配方、源码和重放所需的注册表信息。ZIP 内的 `.cpx-mirror.json` 记录每个文件的 SHA-256。应用分发用 `cpx build --bundle`，库安装前缀用 `cpx export -o <目录>`。离线镜像独立于这两种交付物。

验证某个工程的离线交付，可以在空缓存中执行 `cpx build --locked --offline --registry-dir offline.zip`。历史格式的锁需要其原始索引快照，导出会逐字节保留该快照，并只复制锁选中的版本。`cpx registry verify` 会检查快照中列出的所有版本，适合校验保存了全部历史材料的注册表。

### 联网选项与锁语义

| 调用方式 | 获取与锁规则 |
| --- | --- |
| 未配置在线注册表 | 依赖查询和构建只读本地输入，网络请求为零 |
| 已配置在线注册表（默认） | 按需刷新索引、更新 `cpx.lock` 并下载缺件 |
| `--locked` | 严格校验 `cpx.lock` 与清单一致且不改写锁文件；在线模式下按锁定 SHA-256 补齐缺件，搭配 `--offline` 则严格零网络 |
| `--frozen` | 直接复用现有 `cpx.lock`，跳过刷新检查，禁止联网。按锁联网补件用 `--locked --fetch` |
| `--offline` | 严格断网，禁止任何网络请求（与 `--fetch` 互斥）；缺少对象时报告 `OFFLINE_OBJECT_MISSING` |

`add` 和 `remove` 会编辑锁文件，因此不接受 `--locked` 或 `--frozen`，但可配合 `--offline` 离线编辑。`cpx lock --locked` 可从已配置的在线注册表按现有锁补齐完整矩阵的缓存对象。`cpx registry list --offline`（或 `--frozen`）只查询本地目录或缓存。

`--registry-dir` 优先于 `CPX_REGISTRY_DIR`，两者都指向本地目录或 ZIP。联网配置先加载用户配置目录下的 `cpx-team/registries.toml`，再用工程根 `cpx.toml` 的 `[registries]` 和 `[mirrors]` 覆盖同名条目。`CPX_REGISTRY_CONFIG` 指定的配置文件优先于工程清单。`CPX_MIRROR` 可用 `源前缀=镜像前缀` 覆盖同一条重写规则。

未限定来源的包优先使用显式单源镜像，其次使用配置的默认源。无其他来源配置时，默认开发版使用内置的 `cpx` 快照。配置正式 HTTPS 地址和根公钥的发行程序会使用指定服务。显式的 `注册表/包名` 限定来源。用户配置根级的 `offline = true` 同时禁止注册表和 WASI SDK 联网取件。

`cpx search <包名片段>` 查询匹配的包。用 `cpx info <[注册表/]包名> --json` 读取版本及摘要。两条命令只读取索引元数据。制包时可在配方的 `[port]` 中填写 `description` 和 `license`。新索引还记录特性、支持条件、预编译 ABI 和收据摘要。旧索引可查询版本和修订。

用户配置文件也可声明注册表、镜像和下载策略。以下示例假设 `demo` 使用私有 HTTPS 服务。若服务公开，省略 `token-env`。令牌值由调用环境提供。

```toml
[registries.demo]
url = "https://packages.example.com/cpx"
token-env = "CPX_DEMO_TOKEN"

[transport]
timeout = "30s"
max-concurrent = 4
retries = 2
# ca-bundle = "company-ca.pem"
# proxy = "direct"

[mirrors]
"https://sources.example.com/releases" = "https://mirror.example.com/releases"
```

私有 CA 文件用于补充系统信任根，相对路径以配置文件所在目录为基准。代理默认使用环境设置，`proxy = "direct"` 可直连。Bearer 令牌只发往配置绑定的 HTTPS 来源，同源跳转才保留。镜像可提供首次求解所读的注册表元数据，应配置为你信任的来源。下载的配方与源码仍须通过摘要校验。[协议路径、对象限额和续传](DESIGN.md#sparse-registry)

## 使用精选依赖

`cpx-offline-registry.zip` 可直接传给 cpx，程序在用户缓存内校验并展开。也可提供同内容的 `offline-registry` 目录。将 ZIP 放在工程的上级目录，再在工程根目录运行以下命令。示例假设已将对应可执行文件命名为 `cpx` 并可直接调用，PowerShell 也可以沿用上例的 `& $cpx`。

```sh
cpx add "curated/fmt@=12.2.0" "curated/zstd@=1.5.7" "curated/nlohmann-json@=3.12.0" "curated/zlib@=1.4.0" "curated/cjson@=1.7.19" --registry-dir ../cpx-offline-registry.zip
```

`cpx add` 在同一事务中将这批依赖写入 `cpx.toml` 并更新锁文件。构建时，cpx 按锁取得配方和源码，并将声明的头文件路径、宏和链接输入传给对应目标。要在上例的 `hello` 使用 fmt，可将 `src/main.cpp` 改为以下内容。

```cpp
#include <fmt/format.h>

int main() {
    fmt::print("Hello from fmt!\n");
}
```

```sh
cpx run --registry-dir ../cpx-offline-registry.zip
cpx tree --frozen
cpx tree fmt --frozen
```

`fmt` 提供 `<fmt/format.h>`，`zstd` 提供 `<zstd.h>`，`nlohmann-json` 提供 `<nlohmann/json.hpp>`。`zlib` 提供 `<zlib.h>`，`cjson` 提供 `<cjson/cJSON.h>`。第一次在新机器构建已有锁定工程时，同时提供包含对应快照、配方和源码的 `--registry-dir`。导入缓存后可直接离线复用。保存旧锁时，也应保存对应版本的离线输入。[配方、许可证与重建方法](ports/README.md)

fmt 和 nlohmann-json 的最低标准为 C++11。若工程使用 C++17，可在 `[package]` 声明 `edition = "c++17"`，并在所用配置（如 `[profiles.debug]`）指定 `cxx-standard = "c++17"`。新版精选 ZIP 仅含当前修订。需要重放旧版工程时，请保留原版本的 cpx、清单、锁文件和离线套件。

## 常用操作

`cpx -h` 按任务分组列出命令。`cpx <命令> -h` 显示精简用法，`cpx <命令> --help` 或 `cpx help <命令> [子命令]` 显示详细说明。默认仅在终端使用颜色。可用 `NO_COLOR`、`CLICOLOR_FORCE` 或 `--color` 调整，`TERM=dumb` 关闭自动着色。

| 任务 | 命令或路径 |
| --- | --- |
| 在当前目录或新目录初始化工程 | `cpx init`、`cpx init hello` 或 `cpx init --lib`；默认生成 `src/**/*.cpp` 递归 glob |
| 创建 C 工程、工作区或单文件脚本 | `cpx init math --c --edition c17 --shared`；单文件脚本用 `cpx init --script demo.cpp` |
| 直接运行单个 C/C++ 文件 | `cpx run demo.cpp` 或 `cpx run --with fmt demo.cpp -- arg1` |
| 添加或更新直接依赖 | `cpx add fmt "zlib>=1.3"`，也可用 `-p app` 指定成员 |
| 添加条件依赖 | `cpx add zlib --when os=linux`。重复传入 `--when` 可按键组合条件 |
| 准备命名环境 | `cpx venv --name ci`、`cpx env check --env-name ci --offline` |
| 构建和运行可移植程序 | `cpx run --env-name portable`、`cpx run ./guide.wasm` |
| 批量移除直接依赖 | `cpx remove fmt zstd`（或 `-p app`、`--dev`、`--script demo.cpp`） |
| 生成、校验或升级锁文件 | `cpx lock`、`cpx lock --check`、`cpx lock -P fmt -P zlib`、`cpx lock --upgrade`（`-U`） |
| 同步依赖与 IDE 编译数据库 | `cpx sync` 构建依赖并更新 `.cpx/ide/compile_commands.json` 和 `debug-maps.json`。只刷新 IDE 数据时用 `cpx sync --ide-only` |
| 选择目标和配置 | `cpx build 包名/目标名 --release`（默认 `debug`，构建成功后自动维护 `compile_commands.json`，可用 `--no-ide` 关闭） |
| 直接构建旧 CMake 工程 | 在工程根运行 `cpx build`。同时有 `cpx.toml` 时用 `cpx build --cmake` |
| 选择锁文件中的特性组合 | `cpx build --locked --features threading --condition mode=fast`；`--no-default-features` 关闭默认特性 |
| 查看或反查依赖树 | `cpx tree`、`cpx tree --depth 2`、`cpx tree --invert`、`cpx tree fmt` |
| 查询和校验注册表 | `cpx registry list [包名]`、`cpx registry verify` |
| 写入旧版离线镜像 | `cpx registry publish` |
| 生成可签名的静态稀疏注册表 | `cpx registry pack ./recipe` |
| 为断网机器准备离线依赖镜像 | `cpx export --offline-mirror ../hello-offline.zip`；离线机器用 `cpx build --locked --offline --registry-dir ../hello-offline.zip` |
| 限制并行编译与输出详细度 | `cpx build -j 4`；`-v` 显示缓存命中动作，`-q` 关闭状态摘要；`--color auto\|always\|never` 控制着色 |
| 运行测试组 | `cpx test --jobs 4 --timeout 30s`；`--fail-fast` 在首次失败后停止，`--no-run` 只构建 |
| 传递程序参数 | `cpx run app -- ./input.json`（程序继承调用目录） |
| 交付应用 | `cpx build app --release --bundle --sbom` |
| 导出库及 CMake 桥接 | `cpx export -o ../sdk --cmake --sbom --locked` |
| 检查重编译原因 | `cpx explain 包名 --release`，可加 `--target` 筛选三元组 |
| 清理构建视图和 IDE 输出，或清理分发目录 | `cpx clean` 或 `cpx clean --dist` |
| 管理全局缓存 | `cpx cache dir`、`cpx cache prune --dry-run --max-age 30d`、`cpx cache clean --dry-run` |
| 完整复核工具链 | `cpx sync --ide-only --verify-toolchain` |
| 列出、自动绑定本机编译器 | `cpx compiler list`、`cpx compiler bind` |
| 查看、解除当前工程的绑定 | `cpx compiler info`、`cpx compiler unbind` |
| 临时选择编译器 | `cpx build --compiler auto`、`cpx run --compiler default` |
| 预热工具链、配置 IDE | `cpx compiler prepare --offline`、`cpx compiler configure` |
| 强制自检、恢复工具链 | `cpx compiler check`、`cpx compiler repair --offline` |
| 固定当前主机与目标的版本和摘要 | `cpx compiler pin`，用 `cpx compiler unpin` 解除 |
| 查看耗时、使用本机常驻服务 | `cpx build --timings`、`cpx daemon start`、`cpx build --daemon`、`cpx daemon stop` |
| 查看版本、许可与 Shell 补全 | `cpx version`（`-V`/`--version`）、`cpx --licenses`、`cpx generate-shell-completion powershell\|bash\|zsh\|fish` |
| 为 CMake、Make 和 IDE 准备虚拟环境 | `cpx venv`、`cpx env info`、`cpx exec -- <命令>` |
| 在脚本和 CI 中读取结构化结果 | `cpx build/test/tree/lock/sync/export/explain --json`，配合 `--diagnostic-format=json` 输出带 `code`/`detail`/`hint` 的结构化错误 |

`add` 和 `remove` 都可以一次处理多个直接依赖，且 `add` 默认幂等（重复添加直接更新约束、特性或来源）。整批求解成功后才提交成员清单与根锁文件，任一项失败时保留原文件。在虚拟工作区子包目录运行 `add`、`remove`、`build`、`sync`、`run`、`test`、`tree` 或 SDK 版 `export` 时，省略项目和目标选择即可自动选中当前成员。

`cpx add cpx/fmt` 将选中的版本写成兼容约束（如 `^12.2.0`），以简洁行内表插入 `[dependencies]` 节下。显式写 `cpx/fmt@*` 可保留通配约束，也支持 `cpx/fmt>=12.0`、`cpx/fmt==12.2.0` 写法。按当前注册表更新锁文件时，运行 `cpx lock -P fmt`（可重复指定多个 `-P`）或 `cpx lock --upgrade`（`-U`）。

执行 `cpx add --dev 包名` 将依赖写入 `[dev-dependencies]`。只有该成员自己的 `test` 目标可用这些依赖。用 `cpx test --workspace-package app` 或 `cpx test "app/*"` 只运行 `app` 的测试。

在工作区根的 `[workspace.dependencies]` 中声明 `fmt = { registry = "cpx", version = "^12.2.0" }`，成员可在自己的依赖表中写 `fmt = { workspace = true }`。

`cpx registry list --registry-dir ../cpx-offline-registry.zip --json` 可在工程外查询包、版本、修订、特性和支持条件。`cpx registry verify` 校验当前索引、历史快照和引用的材料。

`build`、`sync`、`test`、`run` 与 `export` 可用一个位置参数选择目标，并可用 `--release` 选择发布配置。`cpx build "app/*"`、`cpx test "app/*"`、`cpx tree "app/*"` 选择成员 `app` 的全部适用目标。

## 虚拟环境

项目清单和锁决定依赖。`cpx venv` 把选中成员、目标和配置的工具与库安装到工程内。无需先安装 CMake，也无需激活 Shell。沿用上面的 `guide` 工程即可验证。

```sh
cpx venv --name ci --frozen
cpx env info --env-name ci --json
cpx env check --env-name ci --offline
cpx exec --env-name ci -- pkg-config --modversion fmt
cpx exec --env-name ci -- cpx-c++ -std=c++20 src/main.cpp -o local.exe
cpx metadata --format-version 2 --env-name ci --frozen
```

示例中的 `local.exe` 是 Windows 原生输出名，在 Linux 上可换成 `local`。`cpx exec` 在宿主上执行工具。普通的 `cpx build`、`run`、`test` 可直接使用环境声明，首次运行前不必先执行 `venv`。

### 命名环境和选择规则

`cpx init --portable` 和 `cpx init --threads` 都生成格式 2 清单。已有原生项目也可将顶层 `format` 调为 `2`，在工作区根清单添加下面两个表，并保留原来的 `[workspace]` 和包声明。

```toml
[environments.default]
profile = "debug"
layout = "isolated"

[environments.ci]
extends = "default"
profile = "release"
```

- 环境可继承一个父环境。`features` 整组替换，`[]` 可清空，`conditions` 按键合并。目标与特性组合须能匹配工作区的求解矩阵。
- `--env-name ci` 只影响当前调用。`cpx env use ci` 将本机偏好写到 `.cpx/selected-env`，仅供交互终端使用。CI、非交互输入和 `--frozen` 忽略此偏好，建议明确写环境名。`--env DIR` 始终表示已有环境路径。
- 默认环境在 `.cpx/env/`，其他环境在 `.cpx/envs/<名称>/`。格式 1 默认保留扁平布局，格式 2 默认按包隔离。`cpx-env.json` 指向当前代次，`generations/<代次>/components.json` 列出组件。每个包在 `pkgs/<包名>/<版本>/<构建标识>/` 保存副本和 `receipt.json`，可查来源、修订与文件摘要。
- 运行 `cpx env repair --env-name ci --verify` 重建已过期环境。工具链变化时先确认兼容性，再显式加 `--upgrade-toolchain`。使用中的环境会拒绝清理或切换。若出现 `ENV_UNOWNED`，先移走提示中的自建文件。
- `cpx clean --env --env-name ci` 只清理指定工程环境。`cpx cache variants --verify --json` 复核全局变体。`cpx explain guide --env-name ci` 解释最近一次构建的缓存决策。

### 接入外部 CMake

已有 CMake 工程可以用同一套环境管理第三方库和工具链。以下例子使用默认环境、本机 CMake 和 Ninja。

```sh
cpx init
cpx add fmt
cpx venv
cpx exec -- cmake -S . -B build -G Ninja
cpx exec -- cmake --build build
```

CMake 工程可以用 `find_package(fmt CONFIG REQUIRED)`，并链接 `fmt::fmt`。编译器在 CMake 缓存中指向环境的 `bin/`。为不同环境使用不同构建目录。通过 `cpx exec` 包裹整个外部构建，可以在执行期间锁定当前环境。Windows 也可选择 MinGW Makefiles。

- `cpx venv` 默认创建 `.cpx/env`，按一个目标平台、构建配置和工作区成员投影依赖。用 `--include-self` 一并导出成员的库，用 `--no-dev` 排除测试依赖。
- 环境会保存创建时的 `--prebuilt` 策略。`env repair` 和自动刷新沿用该策略。用 `sync` 显式指定新的 `--prebuilt` 策略并成功刷新环境后，环境会保存新策略。`sync --frozen` 刷新环境时也禁止联网和改写锁文件。
- 在没有锁文件的工程中，用 `venv --features` 选择未登记的临时组合时，cpx 不创建锁文件。如果随后用 `cpx lock --no-sync-env` 生成锁文件，`cpx env info --json` 会显示 `stale` 为 `true`。运行 `cpx env repair` 可刷新环境。
- `add`、`remove`、改锁的 `lock` 和 `sync` 支持刷新已有工程环境。加 `--no-sync-env` 可跳过。锁变化后，用 `env info --env-name <名称>` 检查其他环境，按需分别修复。
- `cpx exec -- <命令>` 只为一次调用设置变量。要进入子 Shell，运行 `cpx shell`。要激活当前 Shell，在 Bash/Zsh 运行 `source .cpx/env/activate`，在 PowerShell 运行 `. .\.cpx\env\activate.ps1`，完成后运行 `deactivate`。
- 在工程外运行 `cpx venv ./lab` 可创建独立环境。激活后在工程外使用 `add`、`remove` 和 `lock` 管理它。临时依赖可用 `cpx exec --with cpx/fmt -- pkg-config --modversion fmt`，并按需指定 `--registry-dir`。临时环境按预编译策略分别缓存。加 `--locked` 或 `--frozen` 时，需要已有匹配的缓存环境。
- `cpx clean --env` 清理工程环境。默认的 `cpx clean` 保留环境。头文件同名且内容不同时，用 `--layout isolated` 保留各库独立的路径。

默认的 `strict` 隔离清除宿主的头文件和库搜索变量。外部构建按环境的编译器、库和元数据工作。`cpx build`、`run` 和 `test` 继续使用 cpx 自己的工具调用和沙箱。

## 直接构建 CMake 工程

在包含 `CMakeLists.txt` 的工程根运行以下命令。cpx 读取原有文件，由自己的构建引擎编译和链接。默认使用内置工具链，也可以选择本机编译器。

```sh
cpx build
cpx build app --release -DBUILD_EXAMPLES=OFF
cpx run app -- 参数
```

同时存在 `cpx.toml` 时，按清单中的[工程入口配置](#自动配置编译器)选择构建方式。加 `--cmake` 可临时选择原生读取。用 `--project` 指定工程目录或工程文件。`-D` 在本次调用中设置 CMake 变量。

第一版支持常见的 C/C++ 可执行程序、静态库、动态库和接口库。可以用 `add_subdirectory()` 组织多目录工程，用 `include()` 读取工程内 `.cmake` 文件。支持 `set()`、`option()`、基本 `if()` 条件，以及目标的源码、头文件目录、宏定义、语言标准和链接依赖。

构建配置可选 `debug` 和 `release`，对应 `CMAKE_BUILD_TYPE` 的 `Debug` 和 `Release`。cpx 使用自己的编译器默认参数和产物目录。`find_package()`、`FetchContent`、自定义命令及其他超出范围的语法会报 `CMAKE_UNSUPPORTED`，并标出文件和行号。依赖系统头文件或库时使用工具链提供的接口。

## 使用本机已有的编译器

在工程根目录执行以下命令。只想试用一次时，直接运行 `cpx run --compiler auto`。

```sh
cpx compiler list
cpx compiler bind
cpx build
cpx run
```

`list` 列出候选编号、目标以及 C、C++、归档器和链接器的路径。它只检查文件，不运行候选编译器。`bind` 默认按顺序试用匹配目标的组合。cpx 编译 C 库并归档，分别用 C 和 C++17 程序链接它，检查产物格式，不执行自检程序。第一组通过后才保存绑定。请只使用可信的本机安装。

| 需要 | 命令 |
| --- | --- |
| 选择 GCC 和 G++ | `cpx compiler bind gcc` |
| 选择 Clang、使用 MSVC ABI 的 Clang 或原生 MSVC | `cpx compiler bind clang`、`cpx compiler bind clang-msvc`、`cpx compiler bind msvc` |
| 指定某一套安装 | `cpx compiler bind <候选编号>` 或 `cpx compiler bind /usr/bin/g++`。含空格的绝对路径需加引号 |
| 确认当前工程的选择 | `cpx compiler info`。加 `--json` 可读取绑定记录 |
| 只为本次构建更换编译器 | `cpx build --compiler gcc` 或 `cpx build --compiler default`。后者忽略绑定 |
| 重新试编译或解除绑定 | `cpx build --verify-toolchain` 或 `cpx compiler unbind` |

搜索优先考虑 `CC` 和 `CXX` 指向的已知驱动，再检查 `PATH` 中的绝对目录、常见安装位置和 Windows 的 Visual Studio 安装记录。变量可填写程序名或绝对路径。cpx 跳过工程内的候选，不递归扫描整块磁盘。

- **Linux x86_64** 可选 GCC/G++ 或 Clang/Clang++，包括带版本号的配对驱动。使用共享 C++ 运行库时，若依赖宿主提供的运行库，`bundle.json` 会标记 `local-toolchain`。移动程序前请核对目标机上的运行库。
- **Windows x64** 可选 MinGW-w64 布局的 GCC 或 Clang，以及配有 Visual C++ 工具集和 Windows SDK 的 Clang 或 `cl.exe`。后两种使用 [MSVC ABI](#windows-msvc-abi-目标)。普通构建可临时解析该目标。使用 `--locked` 或 `--frozen` 时，需在 `workspace.resolve-targets` 声明该目标并运行 `cpx lock`。

绑定按工作区根目录保存在当前用户的配置目录中。Windows 使用 `%APPDATA%\cpx-team\compilers`，Linux 使用 `$XDG_CONFIG_HOME/cpx-team/compilers` 或 `~/.config/cpx-team/compilers`。绑定操作不修改 `cpx.toml`、`cpx.lock` 或系统 `PATH`。编译工具缺失、路径或摘要变化时，构建报告 `COMPILER_BINDING_STALE`。重新运行 `cpx compiler bind` 可检查并更新绑定。选择失败时保留原记录。

`build`、`run`、`test`、`sync`、原生 SDK 导出和工程内的 `compiler configure` 优先使用本次的 `--compiler`，其次使用与目标匹配的绑定，最后采用默认工具链。单文件运行按所在工作区或源文件目录查找绑定。WASI、独立虚拟环境和外部 CMake 保持原有工具链选择。

使用本机 GNU 目标编译器或 `cl.exe` 时，cpx 重新编译源文件，按文本包含预编译头。模块接口和 C ABI 校验仍需支持这些能力的受管 Clang 工具链。

## 自动配置编译器

日常开发可直接执行 `cpx run`。需要让 IDE 识别头文件和编译参数时，在工程目录执行 `cpx compiler configure`。首次使用会试编译、归档并链接 C 和 C++ 程序，后续配置可复用有效的自检结果。加 `--json` 可读取 `version`、`toolchain_digest`、`check_cached` 和编译器路径。

| 目的 | 命令及行为 |
| --- | --- |
| 查看安装和绑定 | `cpx compiler info` 仅读取索引、文件状态和绑定记录。不会解包或启动编译器 |
| 提前准备开发机或 CI | `cpx compiler prepare --offline` 安装缺失的工具链，复核完整文件树并预热自检。可用 `--target` 和 `--profile` 选择组合 |
| 主动验证驱动和运行库 | `cpx compiler check` 强制自检。MSVC 按当前配置选用 CRT。复核整棵安装树时加 `--verify-toolchain` |
| 恢复缺失或损坏的文件 | `cpx compiler repair --offline` 在临时目录校验受管副本，成功后切换并重新自检。修复不会改写本机 GCC、Clang、Visual Studio 或系统 SDK |

自检记录按管理器版本、工具链摘要、安装代次、目标、编译参数和有效构建配置区分。更换配置或修复工具链后会重新检查。直接使用本机 GNU 目标编译器时，系统头文件和库可随时变化，每次配置都会自检。

`configure` 根据工程入口生成下列配置。

| 工程文件 | 自动操作 |
| --- | --- |
| `CMakeLists.txt` | 由 cpx 读取项目并刷新 `.cpx/ide/compile_commands.json` |
| `cpx.toml` | 按所选配置刷新 `.cpx/ide/compile_commands.json`，供 IDE 使用 |
| 其他目录，包括 Make 工程 | 创建独立环境，供 `cpx exec --env <环境目录> -- make` 调用 |

`build`、`run` 和 `compiler configure` 都优先读取 `cpx.toml`。在工作区中，以根清单的配置为准。缺少清单时，三条命令都尝试读取 `CMakeLists.txt`。也可以在清单中固定工程入口。

```toml
[project]
build-system = "cmake-native"
```

| `build-system` | `build` 和 `run` | `compiler configure` |
| --- | --- | --- |
| `cpx`（默认） | 使用 cpx 的构建目标 | 生成 cpx 工程的编译数据库 |
| `cmake-native` | 读取根目录的 `CMakeLists.txt`，由 cpx 在沙箱中编译、链接 | 用同一入口生成编译数据库 |
| `cmake-external` | 报告外部构建模式，可加 `--cmake` 临时使用原生读取 | 生成供外部 CMake 使用的工具链环境 |

`build` 和 `run` 可加 `--cmake`。`compiler configure` 可用 `--mode cpx`、`--mode cmake-native` 或 `--mode env`。这些参数只影响本次调用。`--project <路径>` 用于指定工程的位置。构建配置默认为 `debug`，可用 `--release` 切换。

```sh
cpx compiler configure --release --json
```

### 调用外部 CMake

在信任工程脚本的情况下，执行 `cpx compiler configure --mode cmake-external --json` 调用本机 CMake。该命令从 `PATH` 查找 CMake，优先使用 Ninja。Windows 可选择 MinGW Makefiles，Linux 可选择 Unix Makefiles。用 `--generator` 指定生成器。环境和构建目录位于 `.cpx/compiler/`。加 `--offline` 或 `--frozen` 时只生成工具链环境。

外部配置生成的 JSON 包含 `build_dir`，可将该目录传给 `cmake --build`。用 `cpx exec --env <environment> -- <程序路径>` 启动依赖环境中动态库的程序。

## 固定工具链版本

在工作区根目录运行 `cpx compiler pin`，自检成功后将 `cpx-toolchain.toml` 纳入 Git。每个主机与目标组合分别记录 `host`、`target`、`flavor`、`version` 和小写十六进制 `sha256`。未固定的组合沿用原有选择顺序。文件中不能指定程序路径或下载地址。

```sh
cpx compiler pin --offline
cpx compiler info --json
cpx build --offline
```

遇到 `TOOLCHAIN_MISMATCH` 时，先核对 `compiler info` 中的工程要求和当前选择。可切换到匹配的发行程序或更新本机绑定。确认需要升级时，重新运行 `compiler pin`，检查差异再提交。`compiler unpin --target <目标>` 只移除当前主机对应的一项。`compiler unbind` 只解除本机绑定。

本机 GCC 和 Clang 的摘要包含驱动路径，同一版本安装在不同路径可能产生不同摘要。需要在多台机器重放时，可优先固定发行工具链。工具链约束与依赖锁 `cpx.lock` 分开维护。

## 轻量版与交叉编译

完整的 `cpx-windows-amd64.exe` 和 `cpx-linux-amd64` 可直接离线构建本机程序。轻量版 `cpx-light-windows-amd64.exe` 和 `cpx-light-linux-amd64` 内含校验索引。首次使用默认编译器时，需要下表中的本机包。已安装并校验的工具链可由两种程序复用。也可以在轻量版中[选择本机编译器](#使用本机已有的编译器)。

| 运行 cpx 的主机 | 轻量版本机包 | 两种版本通用的交叉编译包 | 交叉目标 |
| --- | --- | --- | --- |
| Windows x64 | `cpx-toolchain-windows-amd64.tar.zst` | `cpx-toolchain-windows-amd64-cross.tar.zst` | `x86_64-unknown-linux-gnu` |
| Linux x86_64 | `cpx-toolchain-linux-amd64.tar.zst` | `cpx-toolchain-linux-amd64-cross.tar.zst` | `x86_64-w64-windows-gnu` |

把所需包放到可执行文件旁，或在 `compiler prepare` 和 `compiler repair` 中用 `--source` 指向目录、单个文件或 HTTPS 根地址。下载必须显式加 `--fetch`，`--offline` 和 `--frozen` 禁止下载。也可用 `CPX_TOOLCHAIN_SOURCE` 指定来源。工具链包必须与当前发行程序固定的长度和 SHA-256 一致。

以下示例在 Windows 上准备 Linux 目标。`D:\cpx-tools` 中应有对应的交叉编译包。

```powershell
cpx compiler prepare --target x86_64-unknown-linux-gnu --source D:\cpx-tools --offline
cpx build --target x86_64-unknown-linux-gnu --release --bundle --offline
cpx test --target x86_64-unknown-linux-gnu --no-run --offline
```

在 Linux 上可把目标改为 `x86_64-w64-windows-gnu`。交叉编译会按目标选择发行工具链。把产物复制到目标机运行。普通构建可临时采用目标的原生求解行，不会覆盖原锁。使用 `--locked` 或 `--frozen` 前，先在 `[workspace]` 的 `resolve-targets` 数组中加入相应组合，再执行 `cpx lock`。例如，Windows 生成 Linux 程序时加入以下一项。

```toml
{ host = "x86_64-w64-windows-gnu", target = "x86_64-unknown-linux-gnu" },
```

## 编译耗时与本机服务

`cpx build --timings` 显示依赖解析、工具链加载与校验、沙箱、头文件扫描、编译、链接与归档、缓存读写和 IDE 更新的耗时。`--json` 下读取 `timings_ms`。各阶段累计并行任务的用时，合计可能超过 `total`。加 `-v` 可查看各动作是否命中缓存。

反复构建大型工程时，可显式启动本机服务。常规 `build`、`run` 和 `test` 不依赖该服务。

```sh
cpx daemon start
cpx build --daemon --timings
cpx daemon status --json
cpx daemon stop
```

启动和构建时请使用同一程序、相同的 `--cache-dir` 与编译环境。更换 PATH、编译器环境变量、工具包来源或发行程序后，先停止服务再启动。`daemon serve` 可在前台运行以查看启动错误。服务需要系统支持本机 Unix 域套接字。没有该能力时可直接使用普通构建。

服务按用户、版本系列和缓存目录隔离。每次构建重新检查输入，按文件内容复用预处理结果。`headers_reused` 是进程启动以来的累计复用次数。断开客户端会请求取消对应构建，`daemon stop` 会等待已接收的构建结束。

## Team 共享编译缓存

两个使用相同工具链和编译输入的工程可以通过挂载目录复用编译、静态归档和链接结果。共享目录需支持普通文件、目录和同一目录下的硬链接。发布账户需要读写权限，其他成员只需读取权限。请把共享目录放在工程、本机缓存和用户配置目录之外，并用存储系统的权限限制可读成员。签名不加密二进制内容，调试产物可能含源码信息。

### 发布账户

在可信的 CI 账户中执行初始化。以下示例假定 Linux 将团队存储挂载到 `/mnt/build-cache`。Windows 可换用已映射的目录，例如 `Z:\build-cache`。建议只让受信源码和已审核的构建任务使用发布账户。

```sh
cpx team init --directory /mnt/build-cache
cpx team status --json
cpx build --shared-cache --publish-cache --json
```

`init` 在当前用户的私有目录 `cpx-team-trust` 生成或复用 Ed25519 签名密钥。通过可信渠道把 `public_key` 和 `builder_sha256` 分给成员。不要将 `signing.key` 放入工程、共享目录或 CI 日志。让后续发布任务继续使用同一受保护的用户配置。使用新的发布账户时，成员需要重新核对公钥和指纹。

只有 `build --shared-cache --publish-cache` 会发布。发布前会完整验证工具链，重新扫描编译依赖。已有签名结果可直接使用。共享缓存未命中时应当执行的动作会在本机构建，不会给本机旧缓存补签。发布按动作进行，后续动作失败时，已验证的成功动作仍可复用。

### 只读成员

先从可信渠道取得 64 位十六进制公钥，再在当前用户下配置。以下例子用环境变量传递公钥。Windows PowerShell 请用 `$env:TEAM_PUBLIC_KEY`。

```sh
cpx team trust --directory /mnt/build-cache --public-key "$TEAM_PUBLIC_KEY"
cpx team status --json
cpx build --shared-cache --timings --json
```

核对 `builder_sha256` 与发布方提供的指纹一致。`shared_cache.hits` 是通过签名校验的共享命中数，`misses` 是没有共享记录的动作数，`published` 只统计本次新发布的清单。已有可信的本机命中不会访问对应共享文件，三项都可能为 0。预先启动了[本机服务](#编译耗时与本机服务)时可以加 `--daemon`。

- 仅 `build` 接受共享选项。普通 `build`、`run` 和 `test` 继续本机构建。显式启用共享时，`--offline` 和 `--frozen` 仍可读取已挂载目录，存储连接由操作系统管理。完全断网运行请使用本地挂载的副本，或省略共享选项。
- 共享支持发行版管理的原生工具链和交叉工具链。使用本机编译器绑定的工程可加 `--compiler default`，绑定本身不变。WASI、MSVC 目标和 `--allow-native-tools` 不支持共享。生成器、预编译头、模块专用动作、探针和无法追踪输入的动作不发布。
- 变更角色、目录或公钥前先运行 `cpx team disable`。它解除当前信任，保留发布账户的密钥和共享产物。切换构建者或不使用共享选项时，本机不会复用旧身份下的受管动作映射。
- 收到 `ARTIFACT_UNTRUSTED` 时，查看 `<本机缓存>/diagnostics/quarantine/team/` 下的隔离记录。管理员可在独立环境重建并核对共享目录。损坏对象不会被安装，程序也不会自动改写共享目录。暂时不用共享时可以直接执行 `cpx build`。

## 迁移历史注册表

旧项目使用 `curated` 时，先保存匹配的镜像、清单和锁。要切换到 `cpx`，请在工作区根目录用可读取目标源的配置预览。使用内置快照时，不要把只含 `curated` 的旧 ZIP 指定为本次目标来源。

```sh
cpx registry migrate --from curated --to cpx --offline --json
```

核对涉及的成员、来源、上游版本、配方修订和摘要。需要执行迁移时用相同参数追加 `--apply <预览摘要>`。任一输入变化都会使确认失效。预览允许填充缓存，只有应用时才提交清单与锁。无法保持已锁定的上游版本或无法安全迁移补丁时，命令会停止。迁移后逐个重建已受影响的环境，并执行冻结构建。

## 从 2.x 迁移到 3.0

1. 备份原清单和锁文件。检查 `workspace.resolve-targets`、默认目标和各处的 `when` 条件，移除不再支持的目标及其专用配置。新模板默认使用 `x86_64-w64-windows-gnu` 和 `x86_64-unknown-linux-gnu`。Windows 的 `x86_64-pc-windows-msvc` 仍可显式选择。
2. 使用本地 SDK 时，先核对工具链和 ABI。Linux 发行工具链摘要已变更，请在库工程运行 `cpx export <库目标> -o ../sdk`，将消费工程的 `prefix` 更新为新路径。使用预编译包时，需要维护者为新工具链重新构建。
3. 无外部依赖的工程运行 `cpx lock --offline`。使用精选库时，请准备 3.0 的离线套件，运行 `cpx lock --offline --upgrade --registry-dir ../cpx-offline-registry.zip`。该命令会在版本约束内重新选择依赖，请检查锁文件差异。
4. 运行 `cpx lock --check --offline` 和 `cpx build --frozen`。如需在空缓存中构建，请同时传入 `--registry-dir`。

## 从 1.x 迁移到 2.0

2.0 将 1.x 中重载在 `build`、`tree`、`clean` 上的模式开关拆分为直观的 `uv` 风格一级命令；若误用旧命令或开关，cpx 会直接打印对应的迁移 `hint`。

| 1.x 命令 | 2.0 命令 |
| --- | --- |
| `cpx new [目录]` | `cpx init [目录]`（并新增 `cpx init --script`） |
| `cpx build --lock-only [--upgrade\|--upgrade-pkg pkg]` | `cpx lock [--upgrade\|-P pkg]`（校验锁用 `cpx lock --check`） |
| `cpx build --deps-only`、`cpx build --compile-commands` | `cpx sync`、`cpx sync --ide-only` |
| `cpx build [目标] --export <目录>` | `cpx export [目标] -o <目录>` |
| `cpx build --export-offline <路径>` | `cpx export --offline-mirror <路径>` |
| `cpx build <目标> --explain` | `cpx explain <目标>` |
| `cpx build --pack-port <配方>` | `cpx registry pack <配方>` |
| `cpx tree --registry [包名]` / `--verify` / `--publish` | `cpx registry list [包名]` / `verify` / `publish` |
| `cpx clean --cache`、`cpx clean --purge-cache` | `cpx cache prune`、`cpx cache clean`（查看路径用 `cpx cache dir`） |
| `cpx add --update <pkg>` | 直接运行 `cpx add <pkg>`（默认幂等） |

## 从 0.7.0 迁移脚本

旧脚本可直接改用当前命令。核对早期本地版 1.0.0 的写法时，运行 `git show 94da9c6:README.md`。GitHub 上的 [1.0.0 发行版](https://github.com/lyts825/cpx/blob/v1.0.0/USAGE.md) 已使用 `cpx init`。

| 0.7.0 脚本 | 当前命令 |
| --- | --- |
| `cpx init [目录]`、`cpx new [目录]` | `cpx init [目录]` |
| `cpx why 包名`、`cpx resolve` | `cpx tree 包名`、`cpx lock` |
| `cpx install`、`cpx sync` | `cpx sync`、`cpx sync --ide-only` |
| `cpx export [目标] --output 目录` | `cpx export [目标] -o 目录` |
| `cpx abi-explain 包名` | `cpx explain 包名` |
| `cpx gc`、`cpx gc --purge-cache` | 先用 `cpx cache prune --dry-run` 或 `cpx cache clean --dry-run` 查看影响范围，核对后移除 `--dry-run` |

脚本需要同时禁止联网和改锁时使用 `--frozen`。只要禁止改锁时用 `--locked`，缺少材料时仍可按配置联网获取。

## 编译条件与接口

以下清单让一个 C17 应用在启用 `threading` 时得到宏 `APP_THREADS=1`。将文件保存为 `cpx.toml`，再创建至少一个含 `main` 的 `src/*.c` 文件。示例的矩阵使用 Linux 原生目标，Windows 可换成 `x86_64-w64-windows-gnu`。

```toml
format = 1

[workspace]
resolve-targets = [
  { target = "x86_64-unknown-linux-gnu" },
  { target = "x86_64-unknown-linux-gnu", root-features = ["default", "threading"], conditions = { mode = "fast" } },
]

[package]
name = "calculator"
version = "1.0.0"

[features]
default = []
threading = []

[profiles.debug]
c-standard = "c17"
debug-info = "line-tables"

[[targets]]
name = "calculator"
kind = "bin"
sources = ["src/*.c"]
exclude = ["src/bench.c"]

[[targets.platform]]
when = { feature = "threading", mode = "fast" }
defines = ["APP_THREADS=1"]
```

运行 `cpx lock` 锁定所有声明行，再运行 `cpx build --frozen --features threading --condition mode=fast` 选择第二行。要保留同一组附加特性并关闭默认特性，在矩阵中另声明 `root-features = ["threading"]` 并传入 `--no-default-features`。

`build`、`test`、`run` 和 `tree` 支持 `--all-features`。例如 `cpx tree "app/*" --all-features` 启用成员 `app` 声明的全部根特性。可加 `--no-default-features` 关闭默认特性的自动启用，互斥规则仍生效。未登记的组合可在已有的主机与目标配对上临时求解，原锁文件保留原字节。加 `--frozen` 时须有匹配的矩阵行和锁定解。

`[[targets.platform]]` 可写 `when = { profile = "release" }` 来选择源码、宏或资源。profile 在规划构建时求值。

1.0 工程若曾在矩阵中显式声明名为 `profile` 的自定义条件，仍可用 `--condition profile=旧值` 选择已声明的行。该行的平台分支沿用原条件值，构建选项由 `--profile` 选择。

| 构建配置 | 字段与语义 |
| --- | --- |
| 告警 | profile 和目标均可设置 `warnings = "none"\|"default"\|"all"\|"extra"\|"pedantic"`、`warnings-as-errors = true\|false`。目标设置优先。依赖公开头使用 `-isystem`，自身头目录使用 `-I` |
| 断言 | profile 可设 `defines = ["LOG_LEVEL=2"]` 和 `assertions`。debug 默认启用断言，release 默认关闭，自定义配置在优化级别 0 或 g 时启用。关闭时自动定义 `NDEBUG`，已有显式定义优先 |
| 优化与链接 | profile 可设 `sanitize = ["address", "undefined"]`、`lto = "none"\|"thin"\|"full"`、`strip = "none"\|"debuginfo"\|"symbols"` 和 `gc-sections`。工具链无法提供所需运行库或链接语义时会报告原因 |
| 目标覆盖 | 目标可设 `cxx-standard`、`optimization`、`exceptions`、`rtti`、`visibility = "default"\|"hidden"`。Windows 程序可设 `subsystem = "console"\|"windows"` |
| 静态库 | 在同包目标依赖 `{ name = "core", whole-archive = true }` 或包依赖表的相应条目上设 `whole-archive = true`，可将未被直接引用的静态库对象也链接进产物 |

在目标或其平台分支中声明 `assets = ["data/default.json", { from = "icons/*.png", to = "share/icons/" }]`。源路径相对于声明包，目标路径相对于分发目录。资源与运行文件一起接受校验。读取随程序分发的资源时，以可执行文件所在位置及分发布局为准。

Windows 的 LLVM-MinGW 载荷支持 ASan、UBSan 及二者组合。选择 ASan 时，应用分发目录会包含对应的运行时 DLL。Linux 的 Zig 载荷支持显式 UBSan、ThinLTO 和完整 LTO，未包含 ASan 运行库。启用 UBSan 时，违规程序可能直接触发 trap。C ABI 核验需要原生对象，因此启用 C ABI 契约的目标与 LTO 的组合会在规划时报告原因。

同包库用 `dependencies = ["core"]` 作为私有链接，或在数组内写 `{name = "core", public = true}` 继续传递该库的公开头目录和宏。

### 选择库组件和链接条件

一个包可以用多个 `[[targets]]` 声明库组件。例如，`codec` 提供 `core` 和 `png` 两个库。消费方在依赖声明中按目标名选择所需组件。

```toml
[dependencies]
codec = { registry = "local", version = "^1.0", components = ["core", "png"] }
```

供应方在 `png` 的目标表中设 `default-export = false`，即可让省略 `components` 的依赖只使用 `core`。省略或留空时，cpx 选择适用于当前平台和特性的默认导出库。显式列表也能选择关闭默认导出的库。所选组件的依赖仍随组件解析和链接。

用 `when.linkage` 按库的实际链接形态选择平台分支。下面的宏只在 Windows 构建共享库时启用。通用 `lib` 的链接形态由 profile 决定。程序和测试也可按 profile 的 `linkage` 匹配分支。

```toml
[[targets.platform]]
when = { os = "windows", linkage = "shared" }
defines = ["CODEC_BUILD_DLL"]
```

### 建立本地注册表

假设要发布的头文件在 `source/include/` 下，将配方保存为 `recipe/port.toml`。

```toml
format = 1

[port]
name = "mathkit"
version = "1.0.0"
revision = 1

[build]
driver = "header-only"

[[targets]]
name = "mathkit"
kind = "header-only"
public-headers = ["include"]
```

```sh
cpx registry publish local --recipe ./recipe --source ./source --registry-dir ./mirror
cpx registry verify --registry-dir ./mirror
```

发布命令将配方和源码写入本地注册表目录。`--verify` 可读取目录或离线 ZIP，并使用临时空缓存复算当前索引、历史快照及引用材料的摘要。两个操作都需要 `--registry`，可加 `--json` 输出结构化结果。其他工程可运行 `cpx add local/mathkit --registry-dir <mirror目录>`。

`--source` 也接受上游归档。配方可在 `[source]` 中设 `strip-components = 0`、`1` 或 `2`，去掉路径开头的指定层数。用 `include-files = ["include/**", "LICENSE"]` 匹配去壳后的路径。cpx 校验原归档的全部字节，再从筛选结果计算 `tree-sha256`。发布整个本地目录时用 `strip-components = 0`。

需要覆盖上游文件时，把普通文件放入 `recipe/overlay/`，其中的路径相对于源码树根。需要补丁时，把文件放在 `recipe/patches/`，并在 `[source]` 中按顺序列出 `patches = ["fix.patch"]`。cpx 先合并 overlay，再应用配方补丁，以 `patched-tree-sha256` 固定结果。发布命令核对已填写的摘要，并在注册表中的配方副本补齐省略的源码树摘要。此发布命令读取本地输入。配置在线注册表后，构建可在摘要对象缺失时按配方的 `urls` 获取源码。[配方与锁格式](DESIGN.md#manifests)

### 发布裸文件并合成 STB 实现

将已取得的上游 `stb_image.h` 放在 `source/stb_image.h`。记录该文件的 SHA-256。把以下配方保存为 `recipe/port.toml`。用 64 个十六进制字符填写文件摘要，版本号按你使用的源码填写。

```toml
format = 1

[port]
name = "stb-image"
version = "2.30.0"
revision = 1

[source]
kind = "files"

[[source.files]]
path = "stb_image.h"
sha256 = "<stb_image.h 的 SHA-256>"

[build]
driver = "native"

[[targets]]
name = "stb-image"
kind = "staticlib"

[targets.public-header-map]
"stb/stb_image.h" = "stb_image.h"

[[targets.synthesize]]
name = "stb_impl"
language = "c"
defines = ["STB_IMAGE_IMPLEMENTATION"]
includes = ["stb/stb_image.h"]
```

沿用上一节的发布和校验命令。`--source` 指向文件集合所在的目录。`files` 配方按声明的相对路径读取文件，逐个校验字节后生成源码树。`public-header-map` 让应用使用 `#include <stb/stb_image.h>`。`synthesize` 生成一个定义实现宏的 C 翻译单元，并将它编入静态库。消费方链接该组件即可。同一依赖图中多条边选择同一组件时，共用同一实现。

### 在工作区修补第三方源码

把 unified diff 保存到工作区中，例如 `patches/fix.patch`。计算该文件的 SHA-256，把下面的占位符换成实际的 64 位十六进制摘要。表写在工作区根清单内，键名使用注册表名和包名。

```toml
[patches]
"cpx/zlib" = [{ path = "patches/fix.patch", sha256 = "<补丁文件的 SHA-256>" }]
```

运行 `cpx tree zlib` 查看补丁顺序和源码树摘要。cpx 合并 overlay 并应用配方补丁后，再按数组顺序应用工作区补丁。补丁中的路径相对于源码根，每个 hunk 的行号和上下文都必须匹配。迁移工程时一并复制根清单引用的补丁文件。

### 从目标工具链生成配置头

在需要配置头的 `[[targets]]` 中加入以下片段。示例在该目标的编译环境检查 `stdint.h` 和 `puts`，然后按宏名生成值为 0 或 1 的定义。源码可用 `#include "config.h"` 和 `#if HAVE_STDINT_H` 读取结果。

```toml
[targets.configure]
header = "config.h"

[[targets.configure.probes]]
macro = "HAVE_STDINT_H"
kind = "header"
header = "stdint.h"

[[targets.configure.probes]]
macro = "HAVE_PUTS"
kind = "link"
header = "stdio.h"
symbol = "puts"
```

`kind = "compile"` 接受 `code`，其内容是一段可独立编译的 C 或 C++ 翻译单元。默认语言为 C，可用 `language = "c++"` 切换。探针只编译或链接，结果来自发行文件中的目标工具链。锁定依赖后，可用 `cpx sync --ide-only --frozen` 准备配置头，在首次完整构建之前接入编辑器。要让消费方包含这个头，在 `[targets.configure]` 中设 `public = true`。

需要多个配置头时，把单表写成多个 `[[targets.configure]]`，每张表后面紧随自己的 `[[targets.configure.probes]]`。例如 `header = "mylib/config.h"` 生成可用 `#include <mylib/config.h>` 引用的头。探针默认 `style = "01"`，测试失败写入 0。对使用 `#ifdef` 的上游代码，可设 `style = "undef"`，失败时输出 `/* #undef 宏名 */`。

将上例的 `[targets.configure]` 改为 `[[targets.configure]]`，即可追加下面这个使用模板的配置头。两个静态探针检查目标上 `unsigned long` 占用的字节数和目标字节序。探针只编译，适用于交叉构建。

```toml
[[targets.configure]]
header = "mylib/platform.h"
template = "include/platform.h.in"

[[targets.configure.probes]]
macro = "SIZEOF_LONG"
kind = "sizeof"
type = "unsigned long"

[[targets.configure.probes]]
macro = "IS_LITTLE_ENDIAN"
kind = "endian"
byte-order = "little"
```

将模板保存为 `include/platform.h.in`，路径相对于包的有效源码树。

```c
#ifndef MYLIB_PLATFORM_H
#define MYLIB_PLATFORM_H
#define MYLIB_LONG_SIZE @SIZEOF_LONG@
#cmakedefine01 IS_LITTLE_ENDIAN
#endif
```

`kind = "define"` 用 `symbol` 检查一个宏是否已定义。可用 `header` 先包含指定的头，宏值为 0 也视为已定义。模板可直接用 `@宏名@` 取探针值，可用 `#cmakedefine 宏名 值` 输出条件定义，或用 `#cmakedefine01 宏名` 输出 0 或 1。模板引用的名字须在该配置头的探针中声明。

### 声明纯 C 动态库接口

工作区工程可在 `[package]` 设置 `abi = "c"`，第三方配方在 `[port]` 中设置。再在 `sharedlib` 或 `lib` 目标中声明 `[targets.c-abi]`。下面的例子假设 `include` 已列入该目标的 `public-headers`，且库只公开创建和释放句柄的两个 C 函数。

```toml
[targets.c-abi]
header = "include/handle.h"
exports = ["handle_new", "handle_free"]
ownership = "paired"
release = { handle_new = "handle_free" }
```

只提供借用值的库可写 `ownership = "borrowed"`。构建器检查源码与依赖、公开 C 头的函数声明，以及链接后的导出符号。通过检查的纯 C 边界可以独立链接，使用 C++ 异常、RTTI 或标准库对象的动态库沿用对应平台的共享 C++ 运行库策略。分配和释放的行为仍须由库的实现及运行测试保证。

<a id="generators"></a>

## 生成头文件和源码

在 `[[targets]]` 下用 `[[targets.generate]]` 声明生成动作。`inputs` 和 `outputs` 使用相对路径。cpx 在目标的生成目录中发布输出。声明为源码的输出会加入该目标，生成头可以用 `#include` 引用。`public = true` 只用于头文件，公开头对下游可见，并可随库导出。

### 内置字节数组和模板

在工程中放置 `data/payload.bin`，给需要这些数据的目标增加一项。此例生成 `payload.h`，其中的 C 字节数组名为 `payload`，长度记在 `payload_size`。

```toml
[[targets.generate]]
name = "payload"
kind = "embed"
inputs = ["data/payload.bin"]
outputs = ["payload.h"]
symbol = "payload"
```

用 `template` 将工程元数据和自定义变量写入文本。模板 `templates/version.h.in` 可写 `#define APP_VERSION "@PACKAGE_VERSION@"` 和 `#define APP_PRODUCT "@PRODUCT@"`。内置变量还包括 `@PACKAGE_NAME@`、`@TARGET@` 和 `@PROFILE@`。

```toml
[[targets.generate]]
name = "build-version"
kind = "template"
inputs = ["templates/version.h.in"]
outputs = ["version.h"]
variables = { PRODUCT = "meter" }
```

若生成动作读取另一项的输出，用 `depends-on` 列出前置生成动作的名称，并在 `inputs` 中写出该输出的相对路径。`cpx sync --ide-only` 会准备生成输入，之后可用 `cpx explain <目标>` 查看实际构建中已记录的 `generate/<名称>` 动作和输入变化。

编译数据库的生成器条目引用 `.cpx/work/ide-generators/<摘要>.json`。这份描述记录生成器声明，以及输入和输出的 SHA-256。条目中的重放命令重新准备生成输入，保留本次的目标选择、构建配置和原生工具授权。

### WASI 与工作区原生工具

已有 WASI 模块时，可声明它读取 `data/version.txt` 并写出 `generated/version.h`。把模块放在包内的 `tools/version.wasm`。以下参数引用声明的文件，模块按约定读取参数并打开对应路径。

```toml
[[targets.generate]]
name = "wasi-version"
kind = "wasi"
module = "tools/version.wasm"
inputs = ["data/version.txt"]
outputs = ["generated/version.h"]
args = ["${input:data/version.txt}", "${output:generated/version.h}"]
```

WASI 生成器使用 Preview 1 命令入口。它从只读 `/in` 读取声明的文件，并把声明的输出写到 `/out`。如果模块来自构建依赖，设置 `tool = "codegen"`，并在 `module` 中填写相对于该依赖源码根目录的 `.wasm` 路径。`[build-dependencies]` 按主机求解。用 `[paired-dependencies]` 可关联需要配套版本的主机生成器与目标库。参数中的 `${input:路径}` 和 `${output:路径}` 各自占一个完整参数。

原生工具须由同一工作区的成员提供。比如在应用成员中声明 `[build-dependencies]` 的 `codegen = { path = "../codegen" }`，再在生成动作中写 `kind = "tool"` 和 `tool = "codegen/write_header"`。应用和 `codegen` 都须列在工作区成员中，`write_header` 是 `codegen` 的二进制目标名。每次运行时显式传 `cpx build --allow-native-tools`，`run`、`test` 和 `sync --ide-only` 也可带此选项。缺少执行许可、工具来源不合规或无法建立执行隔离时，cpx 报告 `OFFLINE_TOOL_UNSUPPORTED`。Linux 的原生生成器需要 Landlock ABI 3 或更新版本。

内置和 WASI 生成动作可命中缓存。原生生成器每次调用都会执行。生成内容一致时，下游仍可复用编译和链接结果。

## 复用预编译头和汇编对象

在编译源码的 `[[targets]]` 中设 `pch = "include/prefix.hpp"`，路径指向包内的普通头文件。cpx 按语言和有效编译参数准备预编译头，再供该目标的翻译单元使用。命名模块的接口单元和导入者使用头文件的文本包含参数。修改预编译头或它实际读取的头文件后，相关动作会重新执行。编译数据库分别记录预编译头的生成命令和普通翻译单元的编译命令。翻译单元通过 `-include` 引用源头文件，编辑器可直接读取源码。

普通汇编 `.s` 通过词法审计后可使用动作缓存。`.S` 先预处理，再根据编译器的依赖文件跟踪实际使用的 `#include`。含 `.include`、`.incbin` 或其他无法完整追踪的汇编指令时，cpx 重新汇编，再按实际对象内容判断能否复用归档和链接。

<a id="cpp-modules"></a>

## 使用 C++20 命名模块

将接口单元列入库目标的 `sources`，源文件可用 `.cppm` 或 `.ixx` 后缀。库与应用都使用 C++20 或更新的标准。将以下清单保存到 `mathkit/cpx.toml`。

```toml
format = 1

[package]
name = "mathkit"
version = "1.0.0"

[[targets]]
name = "mathkit"
kind = "staticlib"
sources = ["src/mathkit.cppm"]
cxx-standard = "c++20"
```

在 `src/mathkit.cppm` 声明并导出模块接口。

```cpp
export module mathkit;
export int add_two(int x) { return x + 2; }
```

在同级目录下创建 `app/cpx.toml`。这里通过本地路径引入 `mathkit`，也可用提供该接口的注册表源码包。

```toml
format = 1

[package]
name = "app"
version = "1.0.0"

[dependencies]
mathkit = { path = "../mathkit" }

[[targets]]
name = "app"
kind = "bin"
sources = ["src/main.cpp"]
cxx-standard = "c++20"
```

在 `app/src/main.cpp` 中通过 `import mathkit;` 使用库。

```cpp
import mathkit;

int main() {
    return add_two(40) == 42 ? 0 : 1;
}
```

在 `app` 目录下生成锁文件、运行程序并导出编译数据库。运行成功时程序返回 0。

```sh
cpx lock
cpx run --locked
cpx sync --ide-only --locked
```

cpx 先完成生成和扫描，再按导入关系构建二进制模块接口（BMI）。当前 Windows LLVM-MinGW 和 Linux Zig 发行载荷使用编译器预处理，由 cpx 读取预处理输出中的命名模块声明。带经校验 `clang-scan-deps` 的 Clang 载荷可读取 P1689 格式。导入须有可见的模块提供者，模块重名和循环依赖会在编译前报告。导出的编译数据库为使用方记录实际的模块文件参数。[模块调度](DESIGN.md#module-scheduling)

也可以用 `cpx export --frozen -o ../sdk` 导出应用依赖的 `mathkit` 库。按[私有 SDK 用法](#在另一个工程使用私有-sdk)将应用依赖切换到导出的前缀，再运行 `cpx lock` 和 `cpx run --frozen`。安装前缀随库携带模块接口源文件及其 SHA-256。cpx 校验后为消费方构建 BMI，并链接 SDK 中已有的接口对象。

## 导出库与安装清单

在含有库目标或库依赖的工程中运行以下命令。可在 `build` 后写 `包名/目标名` 选择根目标。选择应用时，cpx 导出该应用依赖的库。

```sh
cpx export -o ../sdk --locked
```

用 `--export` 指定输出目录。命令在标准输出打印安装前缀 `<输出目录>/<内容摘要>` 的绝对路径。每个前缀包含所选库的公开头文件、链接和运行文件、许可，以及 cpx 的 `share/cpx/install.json`。

安装清单记录目标三元组、构建配置、工具链和各库的接口。文件路径相对于安装前缀，复制命令打印的整个目录即可搬移。内容变化会生成新前缀。[在另一个工程使用安装前缀](#binary-dependencies)

通过头文件提供接口的库可以用 CMake 桥接配置导入。假设包和目标名均为 `plainmath`，在库工程执行 `cpx export plainmath -o ../sdk --cmake`，然后把打印的完整前缀传给消费工程的 `-DCMAKE_PREFIX_PATH`。使用与 SDK 目标和 ABI 相容的编译器，并在消费方的 `CMakeLists.txt` 中链接所需组件。

```cmake
find_package(cpx CONFIG REQUIRED)
target_link_libraries(my_app PRIVATE cpx::plainmath::plainmath)
```

导入名称为 `cpx::<包名>::<目标名>`。消费方使用 CMake 3.24 或更新版本读取 `lib/cmake/cpx/cpxConfig.cmake`；cpx 原生构建和导出由自身完成。共享库的运行文件随 SDK 交付。Windows 启动程序时可将前缀的 `bin` 目录加入 `PATH`。

1.2.0-rc.1 还导出格式 1 的 `share/cpx/build-receipt.json`。收据以 `install_sha256` 绑定安装清单，记录动作的参数、设置、逻辑路径，以及生成头文件的摘要和探针结果。实际缓存键 `ActionKey` 与命中情况通过 `cpx build 包名 --explain` 查询。

历史版本导出的本地 SDK 可能只有 `.cpx-install.json` 和 `share/cpx/install.json`。cpx 会逐项校验文件，再检查安装清单中已有的目标、工具链和编译配置。只有满足消费方 ABI 要求的组件才能参与链接。注册表分发的预编译归档需要构建收据。

使用 `--export ../sdk --sbom` 时，软件物料清单位于前缀的 `share/cpx/sbom.spdx.json`；`--bundle --sbom` 将它写到应用分发目录根。清单采用 SPDX 2.3 JSON，可核对构建用到的包、工具链、补丁和许可文件。没有可靠许可证表达式的项标记为 `NOASSERTION`。[SPDX 2.3 规范](https://spdx.github.io/spdx-spec/v2.3/)

<a id="binary-dependencies"></a>

## 工作区元数据

```sh
cpx metadata --format-version 1 --locked --offline --profile release
```

格式 1 的 `schema_version` 固定为 `1`。`workspace` 列出根目录及声明的成员。`graphs` 分开记录各根目标的主机、目标、配置、依赖和已启用特性。`packages` 含公开与私有头目录、宏、配对声明，以及预编译状态。

`cpx metadata --format-version 2 --env-name ci --frozen` 另列 `environment`。若清单声明了命名环境，`workspace.environments` 按名称排序列出它们。`state` 区分 `absent`、`materialized`、`different-selection` 和 `stale`。记录包含环境选择及其来源，已有环境还会给出代次和工具链身份。匹配时可以读取组件索引、构建标识和包收据路径。可执行目标的 `runtime` 说明运行器、ABI、申请的权限及已有描述文件路径。实际授权由启动时决定。

## Windows MSVC ABI 目标

Windows x64 可选择 `x86_64-pc-windows-msvc`。默认使用 Visual Studio 中的 LLVM。也可以通过 `cpx compiler bind msvc` 选用原生 `cl.exe`、`lib.exe` 和 `link.exe`。cpx 一并校验 MSVC 库和 Windows SDK，编译与链接继续在 AppContainer 中运行。

```toml
[workspace]
resolve-targets = [
  { host = "x86_64-w64-windows-gnu", target = "x86_64-pc-windows-msvc" },
]

[profiles.msvc-release]
crt = "MD"
```

```powershell
cpx build --target x86_64-pc-windows-msvc --profile msvc-release --bundle --offline
```

`crt` 支持 `MT`、`MD` 与 `MDd`，分别对应 `/MT`、`/MD` 与 `/MDd`。默认使用 `MT`。使用 `MDd` 的 bundle 在清单内标记为 `local-debug`，用于本地调试和测试。[Microsoft 的调试运行库说明](https://learn.microsoft.com/en-us/cpp/windows/preparing-a-test-machine-to-run-a-debug-executable?view=msvc-170)

## 使用预编译库、私有 SDK 和直连源码

| 库或来源 | 工程用法 |
| --- | --- |
| 预编译静态库 | 配方发布对应目标的静态归档。应用照常声明注册表依赖 |
| 预编译共享库 | 配方发布共享库及所需的运行文件。Windows 需要 DLL 和导入库。应用可用 `cpx build --bundle` 随程序分发 |
| 直连源码归档 | 在 `[dependencies]` 或 `[dev-dependencies]` 中写固定 URL 和归档 SHA-256 |
| 私有 SDK | 将另一个 cpx 工程导出的安装前缀作为本地依赖，可按组件选择库 |

### 声明 SDK 导出名

`cpx venv` 和 `cpx export --cmake` 从同一份安装清单生成 CMake 和 pkg-config 文件。可在项目或 port 的库目标上声明上游惯用名。

```toml
[targets.export]
cmake-package = "ZLIB"
cmake-targets = ["ZLIB::ZLIB"]
cmake-legacy-vars = "ZLIB"
pkg-config = ["zlib"]
```

`cmake-legacy-vars` 是旧式 `*_FOUND`、`*_LIBRARIES` 和 `*_INCLUDE_DIRS` 的前缀。`cmake-targets` 可用 `{linkage}` 插入 `static` 或 `shared`。没有声明时，通用 CMake 名为 `包名::目标名`。

### 从上游 CMake 安装采集 SDK

作者在上游工程根目录准备 `cpx.toml`，声明包名、版本、依赖和一个库目标。目标的 `cmake-package` 与首个 `cmake-targets` 必须对应上游实际安装的 CMake 包与目标。

```sh
cpx export spdlog --from-cmake -o ../sdk --offline \
  -DSPDLOG_FMT_EXTERNAL=ON -DSPDLOG_INSTALL=ON
```

命令需要本机 CMake 和 Ninja 或 Make。它在严格虚拟环境中配置、构建并安装到临时目录，检查 CMake 安装接口、pkg-config 和二进制文件，再发布带构建收据的 SDK。开发版已在 Linux 验证此流程。采集范围为单个已安装的库目标、其公开头文件和可由环境提供的依赖。库与导入库要符合 cpx 的 SDK 命名和装载约定。

### 选择签名预编译产物

原生配方可同时声明锁定源码和 `[[artifacts]]`。制包用 `cpx registry pack --source … --artifacts-dir … --sign-key …`。产物可按 `target`、`profile`、`linkage` 和 `cxx-runtime` 选择。使用端须独立配置签名公钥。

- `--prebuilt=auto` 优先验证匹配的产物。回退需要现有锁中的源码归档和源码树摘要。
- `--prebuilt=only` 要求所选目标依赖的二进制库提供兼容的预编译产物。仅使用头文件的组件无需提供二进制库。
- `--prebuilt=never` 选择源码，纯预编译库会报错。

ABI 比较包含 C++ 标准、异常、RTTI、STL ABI 宏、运行库和 CRT。警告、调试信息及裁剪等设置可单独修改。可用 `--diagnostic-format=json` 读取不匹配的字段。工作区内的 `cpx info 包名 --offline --json` 和 `cpx explain 包名 --json` 可查看记录的差异与回退决策。

### 发布预编译静态库和共享库

先从对应的包版本和配方修订导出 SDK。将安装前缀里的文件打成归档，`.cpx-install.json` 须直接位于归档根，归档还要含 `share/cpx/install.json`、构建收据和所声明的许可文件。把归档以原始 SHA-256 命名，放入 `artifacts` 目录。以下 `port.toml` 发布适用于 Windows x64 的 C 静态库。

```toml
format = 1

[port]
name = "mathkit"
version = "1.0.0"
revision = 1
abi = "c"

[build]
driver = "prebuilt"

[[artifacts]]
when = { target = "x86_64-w64-windows-gnu" }
sha256 = "<预编译归档的 SHA-256>"
abi-contract = { abi = "c" }

[[targets]]
name = "mathkit"
kind = "staticlib"
```

配方可用 `prebuilt-library` 指定库文件。共享库使用 `kind = "sharedlib"`，并可用 `prebuilt-import-library` 指定 Windows 导入库，用 `prebuilt-runtime-files` 列出附带的运行文件。路径均相对于安装前缀，须与安装清单一致。C++ ABI 还需在 `abi-contract` 中指定 `cxx-runtime = "static"` 或 `"shared"`。

```sh
cpx registry pack ./recipe --artifacts-dir ./artifacts --registry-dir ./binary-site --registry-name demo
```

制包校验归档并补齐 `tree-sha256` 和 `receipt-sha256`，把结果写入已发布的配方。在消费工程中，将解析矩阵设为包已发布的目标，再使用与 SDK 一致的构建配置和工具链。以下命令假设 `binary-site` 位于消费工程的上级目录。

```sh
cpx add demo/mathkit --registry-dir ../binary-site
cpx build --frozen --registry-dir ../binary-site
```

锁定后可导出离线 ZIP。应用使用共享库时，可用 `cpx build --bundle` 将运行文件纳入分发目录。

### 在另一个工程使用私有 SDK

假设库工程的包名为 `mathkit`，对外目标也叫 `mathkit`。从库工程的根目录导出安装前缀。

```sh
cpx export mathkit -o ../sdk
```

在应用工程的 `[dependencies]` 表中加入以下依赖。用导出命令实际打印的目录替换路径，`prefix` 指向含 `.cpx-install.json` 的那一层。目录内还需有 `share/cpx/install.json` 和 `share/cpx/build-receipt.json`。依赖名对应已安装的包名，`components` 中填写实际导出的库目标名。

```toml
[dependencies]
mathkit = { prefix = "../sdk/<内容摘要>", components = ["mathkit"] }
```

应用源码可以包含 `mathkit` 的公开头并调用其函数。在应用工程根执行 `cpx build`，有锁后可用 `cpx build --frozen` 重放。多目标工作区可在依赖项加 `when = { target = "x86_64-w64-windows-gnu" }`，仅在对应目标使用该前缀。迁移工程时，按清单指定的相对路径一起复制安装前缀。前缀中的文件或清单发生变化后，冻结构建会报告完整性或锁校验错误。

### 直连带 cpx 清单的源码归档

当上游归档带有 `cpx.toml` 时，可在现有 `[dependencies]` 表中增加一行。例子假设上游包名为 `tiny-math`，归档包含受支持的库目标。将地址和摘要换成实际值。

```toml
[dependencies]
tiny-math = { url = "https://sources.example.com/tiny-math-1.2.3.zip", sha256 = "<归档的 64 位十六进制 SHA-256>" }
```

`sha256` 固定原始归档字节。`cpx.toml` 可位于归档根目录或唯一的顶层目录，声明的包名须与依赖名相同。上游没有清单时，可在同一依赖项加上 `port = "ports/tiny-math.toml"`。路径相对于声明依赖的清单，配方须声明同名包和相同的 `source.sha256`。也可指向包含 `port.toml` 的配方目录。测试专用的直连依赖可以写在 `[dev-dependencies]`。

将依赖写入清单后运行 `cpx build`，再用 `cpx export --offline-mirror ../source-inputs.zip` 为离线机器准备所需对象。在线补齐锁定的归档可用 `--locked --fetch`。下载沿用注册表的 HTTPS、镜像和凭据规则。离线时可从本地镜像或缓存取得归档。

## 从原生项目制包

在库的 `cpx.toml` 中维护版本和公开编译接口。可在 `[package]` 增加许可证与文件筛选规则。

```toml
[package]
name = "mathkit"
version = "1.0.0"
license = "MIT"
license-file = "legal/terms.txt"
description = "整数运算库"
repository = "https://example.com/mathkit"
include = ["src/**", "include/**", "tests/**", "legal/**"]
exclude = ["src/experiments/**"]
```

制包跳过 `.cpx/`、版本控制目录、`build/`、`dist/`、工程清单和锁文件。工作区依赖会展平。依赖同时声明 `path` 和 `version` 时，本地构建读取路径，发布配方保留版本约束。可加 `registry` 指定发布后的来源。

```sh
cpx package -o ../review --registry-dir ../site
cpx publish --dry-run --registry-dir ../site
cpx publish --registry-dir ../site --sign-key ../publisher.pem
```

`--registry-dir` 可提供验证依赖所需的本地目录。`publish` 将该目录用作输出。签名私钥须位于工作区之外。工作区可用 `--package <包名>` 选择库包。

命令先将源码和配方放进临时注册表，再用空缓存建立独立消费工程。校验包括公开头编译、链接和 CMake SDK 导出。测试目标设 `consumer-test = true` 时，还会在独立工程中编译并运行测试源码。测试只能使用发布后的库接口。任何检查失败都会中止输出。

<a id="pack-port"></a>

## 制作并签名静态注册表

将 `port.toml` 和补丁放入配方目录。源码可提供本地目录或上游归档。裸文件集合使用包含这些文件的目录。制包默认检查有效源码树根目录中的 `LICENSE`、`LICENCE` 或 `COPYING` 等许可证文件。

若许可证位于其他位置，在 `[port]` 设置 `license-file = "legal/terms.txt"`。制包会核对最终源码树中该文件的摘要，并要求它是非空普通文件。以下命令把已有的 `recipe` 和 `source` 打包到 `site`。

```sh
cpx registry pack ./recipe --source ./source --registry-dir ./site --registry-name demo
```

制包会校验声明的摘要和补丁，并输出配方、源码及有效树的摘要。可加 `--json` 读取结果。`--registry-name` 省略时，已有目录沿用原名，新目录使用 `local`。`--registry-dir` 也可由 `CPX_REGISTRY_DIR` 提供。

打包结果可直接作为本地注册表查询和消费，也可把目录内的文件放到 HTTPS 静态服务。服务以 `config.json` 所在目录作为注册表根。发布后按在线注册表流程查询或添加包。为某个工程准备 ZIP 时，从该工程的现有锁运行 `cpx export --offline-mirror`。[在线注册表流程](#online-registry)

### 使用 Ed25519 签名

为制包命令加上 `--sign-key`，传入 PKCS#8 PEM 格式的 Ed25519 私钥文件。将私钥放在制包输入和输出目录之外。发布时只复制注册表输出目录。客户端应通过独立可信渠道取得公钥。

```sh
cpx registry pack ./recipe --source ./source --registry-dir ./signed-site --registry-name demo --sign-key ./publisher.pem
```

为预编译配方签名时，使用 `--artifacts-dir` 配合 `--sign-key`。制包会为已验证的构建收据写入独立的签名证明，原归档按已有摘要保存。

在客户端的 `registries.toml` 声明注册表地址和公钥。键名为 `cpx registry pack` 输出的 `signing-key`，即原始 32 字节公钥的 SHA-256 指纹。值为这 32 字节的标准 Base64 编码，可从发布者的 `config.json` 载荷中读取 `trusted-keys`。将示例地址、指纹和公钥替换为实际发布值。

```toml
[registries.demo]
url = "https://packages.example.com/cpx"
require-signature = true

[registries.demo.trusted-keys]
"<公钥的 64 位十六进制 SHA-256>" = "<原始 Ed25519 公钥的 Base64>"
```

开启 `require-signature` 后，客户端要求受信签名通过验证。严格离线重放仍需要适用的信任配置和镜像内的验证材料。[签名协议](DESIGN.md#registry-signatures)

### 撤回配方和本机禁用

维护者可在本地稀疏源上执行 `cpx registry yank 'sqlite3@3.55.0#1' --registry-dir ./site --json`。已签名目录须追加 `--sign-key <私钥路径>`。预览返回 `plan_sha256`，用相同选项追加 `--apply <摘要>` 生效。需要恢复时加 `--undo` 重新预览并确认。撤回只排除新的选择，旧锁仍能引用历史证明。

需要连已锁定的修订也拒绝时，将 `CPX_REVOCATIONS` 指向可信的本地 TOML 文件，使用绝对路径。以下是示例策略，包名仅用于说明语法。

```toml
format = 1
[revoked]
"company/example@1.0.0#2" = "内部公告 001，升级到修复版"
```

当前客户端核验配方及使用受管环境时会检查该清单。命中后返回完整性错误，维护者需显式更新依赖并重建。已交付的程序、旧版工具及绕过受管入口的进程不受本机策略追溯控制。

## 从源码重建发行文件

本节供维护者制作发行文件。Python 和 Go 只用于制作阶段。以下命令从仓库根目录执行，使用 Python 3.11 或更高版本。在 Windows 的 PowerShell 中可将 `python3` 换为 `py -3`。引导脚本安装到项目私有目录，发行构建固定使用 Go 1.27.4。

```sh
python3 scripts/bootstrap_go.py
./.bootstrap/go/bin/go mod download
./.bootstrap/go/bin/go mod verify
python3 scripts/fetch_posix.py linux-amd64
python3 scripts/package.py --platform windows-amd64 --fetch-windows --prepare
python3 scripts/make_registry.py --fetch
python3 scripts/package.py --fetch-registry --fetch-wasi --with-wasi-sdk --with-light --with-cross
```

脚本读取 `internal/version/VERSION`，向 `dist/<软件版本>/` 写入两端的完整程序、轻量版、`cpx-vm`、四个工具链包、两份注册表 ZIP、两份 WASI SDK 和 `SHA256SUMS`。单平台可指定 `--platform windows-amd64` 或 `--platform linux-amd64`。按需省略 `--with-light`、`--with-cross` 或 `--fetch-wasi --with-wasi-sdk`。

上游工具归档位于 `.bootstrap/`。Windows 交叉编译包还使用 Linux 的 Zig 归档和 [固定的目标运行库](release/cross.json)。在 Linux x86_64 上用 Python 3.12 或更高版本和 GNU objcopy 2.46 执行 `python3 scripts/prepare_linux_sysroot.py`，可生成并核对 `.bootstrap/cpx-linux-sysroot.tar`。仓库内的固定副本和 Linux 私有共享运行库位于 `release/runtime/linux-amd64/`。共享运行库可用 `python3 scripts/fetch_posix.py linux-amd64 --build-linux-runtime` 重建。

制作脚本使用 `go.mod` 固定版本的纯 Go Zstandard 编码器。工具链原始归档、精选源码和 Go 模块备齐后，可断网重复制作。Windows 上引导得到的 Go 位于 `.bootstrap/go/bin/go.exe`。

默认打包会生成 `cpx-registry.zip` 并将同一快照嵌入两端管理器。`--no-bundled-registry` 可关闭快照。生产地址与独立信任根须通过 `--official-registry-url` 和 `--official-registry-key` 同时指定。前者为 HTTPS 根地址，后者为原始 32 字节 Ed25519 公钥的标准 Base64。生产模式要求验签，并关闭内置快照回退。

### 发行签名和回归验收

使用与目标版本一致的可信源码验证发行文件。签名在独立受控的发行目录完成，私钥须放在目录外。接收者需要从独立渠道获得公钥。

```sh
go run ./scripts/releaseauth sign --dir "$DIST" --sign-key "$SIGNING_KEY"
go run ./scripts/releaseauth verify --dir "$DIST" --public-key "$PUBLIC_KEY"
go run ./scripts/releaseauth verify --dir "$DIST" --public-key "$PUBLIC_KEY" --file cpx-linux-amd64
```

签名覆盖软件版本和 `SHA256SUMS` 的精确内容，生成 `SHA256SUMS.sig`。整套校验逐项读取清单所列文件。单文件校验需要该文件和两份清单文件。已签名目录不能直接重新打包。

### 运行回归检查

Git 只保存 [`release/verification.json`](release/verification.json) 中的版本、摘要、文件数和套件名。测试源码和 Wasm 样例保存在私有验证包中。请勿把验证包提交到 Git 或上传为公开附件。

**本地验证**　将项目私有 Go 的 `bin` 目录加入 `PATH`，在对应版本的干净检出中运行 `python3 scripts/release_gate.py verify ../verification.zip`。需要竞态检测时加 `--race`。本地命令会显示失败详情。

**更新验证包**　仅在输入变化时，由维护者在测试材料齐全的可信机器上执行以下步骤。先用 GitHub CLI 登录有权限管理环境密钥的账户。

1. 运行 `python3 scripts/release_gate.py pack ../verification.zip --update-pin`，使用空闲的输出路径，核对清单变化。
2. 按上面的命令验证新包。确认 GitHub Actions 环境 `cpx-verification-team` 仅允许分支 `team` 和标签 `v*-team.*`。
3. 运行 `python3 scripts/release_gate.py upload ../verification.zip --repo lyts825/cpx`。脚本按 SHA-256 区分验证包，压缩后通过 GitHub CLI 加密分片。上传成功后再推送新清单。旧版本仍需重跑时保留对应的密钥。

拉取请求和普通开发分支运行公开的构建、静态检查和离线检查。受信任的分支和标签还要在 Windows 和 Linux 上还原验证包并执行回归，Linux 启用竞态检测。缺片、摘要或清单不符、测试失败、任一必需套件没有实际通过的用例，都会阻止打包。 Team 版使用独立的验收摘要，打包产物名为 `cpx-team-release`。

**定位失败用例**　公开日志用 `case` 标识顶层用例，值为用例函数名的 SHA-256 前 12 个小写十六进制字符。`hints` 只列出可识别的行号和预设错误类别。请在本机用同一份验证包复现，查看完整输出。
