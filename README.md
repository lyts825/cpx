# cpx

cpx 是 Windows x64 和 Linux x86_64 上的 C/C++ 命令行工具。它用 `cpx.toml` 声明工程和依赖，用 `cpx.lock` 重放构建。完整版自带原生工具链和离线库，支持构建、运行、测试和 SDK 导出。

[GitHub Releases](https://github.com/lyts825/cpx/releases) · [快速开始](#quick-start) · [使用指南](docs/USAGE.md) · [命令速查](docs/commands.md) · [版本记录](CHANGELOG.md)

<a id="quick-start"></a>

## 安装并运行

从 [GitHub Releases](https://github.com/lyts825/cpx/releases) 下载 `cpx-windows-amd64.exe` 或 `cpx-linux-amd64`，用同版的 `SHA256SUMS` 核对摘要。当前公开下载版为 [1.0.0](https://github.com/lyts825/cpx/releases/tag/v1.0.0)，使用细节见[该版指南](https://github.com/lyts825/cpx/blob/v1.0.0/USAGE.md)。在二进制所在目录打开终端，并确认 `hello` 目录尚未存在。

本分支记录个人开发版。源码版本见 [`internal/version/VERSION`](internal/version/VERSION)，构建方式见[发行指南](docs/release.md#build)。需要共享编译缓存时，见 [Team 版](https://github.com/lyts825/cpx/tree/team)。

### Windows PowerShell

```powershell
$cpx = (Resolve-Path .\cpx-windows-amd64.exe).Path
& $cpx version --json
& $cpx init hello
Set-Location hello
& $cpx run --offline
& $cpx test --frozen
```

### Linux

```sh
chmod +x ./cpx-linux-amd64
cpx="$PWD/cpx-linux-amd64"
"$cpx" version --json
"$cpx" init hello
cd hello
"$cpx" run --offline
"$cpx" test --frozen
```

首次运行时，`run` 解包工具链并构建程序，输出 `Hello from hello!`。随后 `test` 使用已有锁文件运行模板测试，结果应为 `PASS  hello-test`。

下一步可以[添加 fmt 并打印 `answer=42`](docs/dependencies.md#add-fmt)。

下文统一用 `cpx` 表示可执行程序。沿用上面的终端时，PowerShell 用 `& $cpx`，Linux 用 `"$cpx"` 替换命令开头的 `cpx`。

## 常用操作

| 想做什么 | 在工程目录执行 |
| --- | --- |
| 运行程序并传参 | `cpx run -- input.txt` |
| 运行全部适用测试 | `cpx test` |
| 查看谁引入了 fmt | `cpx tree fmt` |
| 离线检查清单与锁是否一致 | `cpx lock --check --offline` |
| 按现有锁离线构建 | `cpx build --frozen` |
| 只更新 IDE 编译数据库 | `cpx sync --ide-only` |
| 打包发布配置的程序 | `cpx build --release --bundle --sbom` |
| 查看具体命令用法 | `cpx build --help` |

默认模板使用 C++20，递归收集 `src/**/*.cpp` 和 `tests/**/*.cpp`。从上级目录运行 `cpx init greeter --lib` 可以创建静态库，`cpx init hello-c --c` 可以创建 C 工程。

构建成功后，把源码、`cpx.toml`、`cpx.lock` 和可选的 `cpx-toolchain.toml` 一起提交。默认工程使用格式 1 的清单和格式 2 的锁文件，为 Windows 和 Linux 分别锁定程序和测试，共 4 个组合。`.cpx/` 存放本机生成的文件，包括 `.cpx/ide/compile_commands.json`。

<a id="guides"></a>

## 按任务查文档

| 任务 | 操作指南 |
| --- | --- |
| 添加和更新依赖 | [添加 fmt](docs/dependencies.md) · <a id="联网选项与锁语义"></a>[联网和锁文件](docs/dependencies.md#lock-options) · <a id="配置注册表并构建"></a><a id="online-registry"></a>[配置其他来源](docs/dependencies.md#online-registry) · <a id="在工作区修补第三方源码"></a>[补丁](docs/dependencies.md#patches) |
| 离线构建 | <a id="下载第三方库并离线构建"></a>[内置库与平台支持](docs/dependencies.md#bundled-packages) · <a id="导出-zip-并在空缓存中重放"></a>[导出和重放 ZIP](docs/dependencies.md#offline-mirror) · <a id="使用精选依赖"></a>[旧版精选包](docs/dependencies.md#curated) |
| 运行脚本和配置目标 | <a id="单文件-cc-脚本模式零样板运行"></a>[单文件脚本](docs/build.md#scripts) · <a id="编译条件与接口"></a><a id="选择库组件和链接条件"></a>[条件和组件](docs/build.md#conditions) · <a id="从目标工具链生成配置头"></a>[配置头](docs/build.md#config-headers) · <a id="声明纯-c-动态库接口"></a>[C 动态库](docs/build.md#c-abi) |
| 生成源码和加快编译 | <a id="生成头文件和源码"></a><a id="generators"></a><a id="内置字节数组和模板"></a><a id="wasi-与工作区原生工具"></a>[生成器](docs/build.md#generators) · <a id="复用预编译头和汇编对象"></a>[预编译头和汇编](docs/build.md#precompiled-headers) · <a id="使用-c20-命名模块"></a><a id="cpp-modules"></a>[C++20 模块](docs/build.md#cpp-modules) · <a id="编译耗时与本机服务"></a>[耗时和本机服务](docs/toolchains.md#timings) |
| 接入 IDE 和 CMake | <a id="直接构建-cmake-工程"></a>[直接构建 CMake 工程](docs/toolchains.md#native-cmake) · <a id="接入外部-cmake"></a><a id="调用外部-cmake"></a>[调用外部 CMake](docs/environments.md#external-cmake) · <a id="虚拟环境"></a><a id="命名环境和选择规则"></a>[虚拟环境](docs/environments.md#venv) · <a id="工作区元数据"></a>[工作区元数据](docs/environments.md#metadata) |
| 选择编译器 | <a id="使用本机已有的编译器"></a>[使用本机编译器](docs/toolchains.md#local-compiler) · <a id="自动配置编译器"></a>[配置和修复](docs/toolchains.md#configure) · <a id="固定工具链版本"></a>[固定版本](docs/toolchains.md#pin-toolchain) · <a id="轻量版与交叉编译"></a>[轻量版与交叉编译](docs/toolchains.md#cross-compilation) · <a id="windows-msvc-abi-目标"></a>[MSVC](docs/toolchains.md#msvc) |
| 跨系统运行 | <a id="用同一份源码运行原生程序和-wasm"></a>[构建 Wasm](docs/wasm.md#quick-start) · <a id="选择-wasm-执行引擎"></a>[执行引擎](docs/wasm.md#engines) · <a id="多线程-wasm"></a><a id="已有项目同时保留两种-wasm-目标"></a>[多线程](docs/wasm.md#threads) · <a id="wasm-适用范围和权限"></a>[目录权限](docs/wasm.md#permissions) · <a id="用-sqlite-保存数据"></a>[SQLite 记账](docs/wasm.md#sqlite-storage) |
| 交付程序和库 | [分发应用](docs/sdk.md) · <a id="导出库与安装清单"></a><a id="声明-sdk-导出名"></a><a id="从上游-cmake-安装采集-sdk"></a>[导出 SDK](docs/sdk.md#export) · <a id="在另一个工程使用私有-sdk"></a>[私有 SDK](docs/sdk.md#private-sdk) · <a id="使用预编译库私有-sdk-和直连源码"></a><a id="binary-dependencies"></a><a id="选择签名预编译产物"></a><a id="发布预编译静态库和共享库"></a>[预编译库](docs/sdk.md#binary-dependencies) · <a id="直连带-cpx-清单的源码归档"></a>[源码归档](docs/sdk.md#source-archive) |
| 维护注册表 | <a id="建立本地注册表"></a><a id="发布裸文件并合成-stb-实现"></a>[本地配方](docs/registry.md#local-registry) · <a id="从原生项目制包"></a>[从项目制包](docs/registry.md#package-project) · <a id="制作并签名静态注册表"></a><a id="pack-port"></a>[静态注册表](docs/registry.md#pack-port) · <a id="使用-ed25519-签名"></a>[签名](docs/registry.md#signing) · <a id="撤回配方和本机禁用"></a>[撤回](docs/registry.md#revocation) |
| 迁移旧工程 | <a id="从-2x-迁移到-30"></a>[2.x → 3.0](docs/migration.md#from-2-x) · <a id="从-1x-迁移到-20"></a>[早期 1.x 命令](docs/migration.md#from-1-x) · <a id="从-070-迁移脚本"></a>[0.7 脚本](docs/migration.md#from-0-7) · <a id="迁移历史注册表"></a>[迁移旧源](docs/migration.md#registry) |
| 构建和核验 cpx | <a id="从源码重建发行文件"></a>[从源码打包](docs/release.md#build) · <a id="发行签名和回归验收"></a>[签名与回归验收](docs/release.md#verification) · [设计说明](docs/DESIGN.md) |

<a id="libraries"></a>

## 使用 cpx 应用库

下表链接到 8 个示例。进入各自目录后，按示例说明运行。文中提到的早期版本是当时的验证版本，当前开发版仍可运行这些示例。

先查[配方与平台列表](ports/README.md)，确认库支持你的目标平台。下面每条命令都可以单独执行。`net`、`http`、`websocket` 只支持原生工程。只处理 IP、网段或 URL 时，原生和 Wasm 工程都可以用 `cpx add cpx/ip cpx/url --offline`。

```sh
cpx add cpx/fault --offline
cpx add cpx/table cpx/date cpx/decimal --offline
cpx add cpx/config cpx/store cpx/diag --offline
cpx add cpx/net cpx/http cpx/websocket --offline
```

| 用途 | 库 | 从这里开始 |
| --- | --- | --- |
| 声明错误类型、传播原因、按错误码恢复和捕获原生 C++ 异常 | `fault` | [错误处理指南](ports/FAULT.md) · [结算示例](examples/checkout/README.md) |
| 排名、区间查询、路径规划、文本检索和统计 | `algorithms` 整包，或按需选择 35 个子库 | [基础算法](ports/ALGORITHMS.md) · [扩展算法](ports/ADVANCED.md) · [algokit 示例](examples/algokit/README.md) |
| 调整列表顺序、分配会议室、计算工期、查找空档、回放网络变更 | `sequence`、`schedule`、`rangeset`、`timeline` 等 | [实用算法](ports/PRACTICAL.md) · [algolab 示例](examples/algolab/README.md) |
| 分配任务、规划路线、拟合参数、沿线选址、权衡成本和收益 | `optimize` 中的遗传算法、模拟退火、Adam、NSGA-II 等 16 种方法 | [优化算法](ports/OPTIMIZE.md) · [optlab 示例](examples/optlab/README.md) |
| 计算一阶导数和梯度，或只写损失函数来拟合参数 | `autodiff`，投影梯度法和 Adam 自动调用 | [自动求导](ports/AUTODIFF.md) · [求解器用法](ports/OPTIMIZE.md#gradient) |
| 解析 IP 和 URL，收发 TCP、UDP、HTTP(S) 和 WebSocket 消息 | `ip`、`url`、`net`、`http`、`websocket` | [网络库指南](ports/NETWORK.md) · [本机便笺](examples/netnote/README.md) |
| 筛选文件、合并项目名、按周汇总 CSV 和 TSV | `args`、`glob`、`text`、`date`、`decimal`、`table` | [工时周报](examples/worklog/README.md) |
| 转换 Base64、十六进制和 URL 参数 | `codec` | [日常工具库](ports/DAILY.md#codec) |
| 查询应用信息、访问目录、并行循环和读取内嵌资源 | `app`、`fs`、`task`、`embed` | [单词统计](examples/wordcount/README.md) |
| 读取配置、保存设置、输出文本或 JSON 诊断 | `config`、`store`、`diag` | [设置管理](examples/settings/README.md) |
| 在原生和 Wasm 环境记账，导出压缩数据 | `sqlite3`、`zstd`、`xxhash` | [SQLite 记账](examples/ledger/README.md) |
| 从构建动作声明的输入生成头文件 | `gen` | [版本号生成器](examples/versiongen/README.md) |
| 检查依赖路径、预览锁文件变化、打包和跨环境比对 | `project`、`test` | [宿主脚本接口](ports/LIBRARIES.md#host-scripts) |

在仓库根目录运行以下命令，用两份示例数据生成周报。结果合计 5 条记录，共 7.00 小时。这组工具库的单文件用法见[日常工具库](ports/DAILY.md)。

```sh
cd examples/worklog
cpx run --frozen -- --week 2026-12-09 --format csv
```

C++ 接口要求 C++17 或更新标准。`app`、`fs`、`task`、`embed`、`diag`、`fault` 和 `gen` 还提供同名 C 头文件。构建时，cpx 为程序或测试生成应用信息、Wasm 目录声明及资源索引。资源表 `[targets.assets]` 将数据嵌入程序，`assets = [...]` 将文件复制到分发目录。

`project` 和 `test` 只在宿主上运行。需要构建 Wasm 的项目可将这两个依赖写进单文件脚本，参见 [release.cpp](examples/settings/release.cpp)。应用本身只依赖适用于目标平台的库。

## 许可证

项目源码采用 [MIT 许可证](LICENSE)。第三方组件的许可见 [发行许可清单](release/licenses/SOURCES.json)。
