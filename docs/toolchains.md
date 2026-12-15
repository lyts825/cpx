# 编译器、CMake 与交叉编译

[cpx 首页](../README.md) · [命令速查](commands.md) · [故障排查](commands.md#troubleshooting)

完整版可以直接构建本机项目。Windows x64 默认使用 LLVM-MinGW 和 UCRT，Linux x86_64 使用 Zig 的 Clang 驱动和 glibc。`compiler bind` 在本机选择编译器，`compiler pin` 把主机和目标要求写入可提交的配置。

[CMake 工程](#native-cmake) · [本机编译器](#local-compiler) · [自动配置](#configure) · [外部 CMake](#external-cmake) · [固定版本](#pin-toolchain) · [轻量版与交叉编译](#cross-compilation) · [MSVC](#msvc) · [耗时与本机服务](#timings)

<a id="native-cmake"></a>

## 直接构建 CMake 工程

在包含 `CMakeLists.txt` 的工程根运行以下命令。cpx 读取原有文件，由自己的构建引擎编译和链接。默认使用内置工具链，也可以选择本机编译器。

```sh
cpx build
cpx build app --release -DBUILD_EXAMPLES=OFF
cpx run app -- 参数
```

同时存在 `cpx.toml` 时，按清单中的[工程入口配置](#configure)选择构建方式。加 `--cmake` 可临时选择原生读取。用 `--project` 指定工程目录或工程文件。`-D` 在本次调用中设置 CMake 变量。

cpx 支持常见的 C/C++ 可执行程序、静态库、动态库和接口库。可以用 `add_subdirectory()` 组织多目录工程，用 `include()` 读取工程内 `.cmake` 文件。支持 `set()`、`option()`、基本 `if()` 条件，以及目标的源码、头文件目录、宏定义、语言标准和链接依赖。

构建配置可选 `debug` 和 `release`，对应 `CMAKE_BUILD_TYPE` 的 `Debug` 和 `Release`。cpx 使用自己的编译器默认参数和产物目录。`find_package()`、`FetchContent`、自定义命令及其他超出范围的语法会报 `CMAKE_UNSUPPORTED`，并标出文件和行号。遇到这类项目，可以[在项目环境中调用外部 CMake](environments.md#external-cmake)。依赖系统头文件或库时使用工具链提供的接口。

<a id="local-compiler"></a>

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
- **Windows x64** 可选 MinGW-w64 布局的 GCC 或 Clang，以及配有 Visual C++ 工具集和 Windows SDK 的 Clang 或 `cl.exe`。后两种使用 [MSVC ABI](#msvc)。普通构建可临时解析该目标。使用 `--locked` 或 `--frozen` 时，需在 `workspace.resolve-targets` 声明该目标并运行 `cpx lock`。

绑定按工作区根目录保存在当前用户的配置目录中。Windows 使用 `%APPDATA%\cpx\compilers`，Linux 使用 `$XDG_CONFIG_HOME/cpx/compilers` 或 `~/.config/cpx/compilers`。绑定操作不修改 `cpx.toml`、`cpx.lock` 或系统 `PATH`。编译工具缺失、路径或摘要变化时，构建报告 `COMPILER_BINDING_STALE`。重新运行 `cpx compiler bind` 可检查并更新绑定。选择失败时保留原记录。

`build`、`run`、`test`、`sync`、原生 SDK 导出和工程内的 `compiler configure` 优先使用本次的 `--compiler`，其次使用与目标匹配的绑定，最后采用默认工具链。单文件运行按所在工作区或源文件目录查找绑定。WASI、独立虚拟环境和外部 CMake 保持原有工具链选择。

使用本机 GNU 目标编译器或 `cl.exe` 时，cpx 重新编译源文件，按文本包含预编译头。模块接口和 C ABI 校验仍需支持这些能力的受管 Clang 工具链。

<a id="configure"></a>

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

<a id="external-cmake"></a>

## 调用外部 CMake

在信任工程脚本的情况下，执行 `cpx compiler configure --mode cmake-external --json` 调用本机 CMake。该命令从 `PATH` 查找 CMake，优先使用 Ninja。Windows 可选择 MinGW Makefiles，Linux 可选择 Unix Makefiles。用 `--generator` 指定生成器。环境和构建目录位于 `.cpx/compiler/`。加 `--offline` 或 `--frozen` 时只生成工具链环境。

外部配置生成的 JSON 包含 `build_dir`，可将该目录传给 `cmake --build`。用 `cpx exec --env <environment> -- <程序路径>` 启动依赖环境中动态库的程序。

<a id="pin-toolchain"></a>

## 固定工具链版本

在工作区根目录运行 `cpx compiler pin`，自检成功后将 `cpx-toolchain.toml` 纳入 Git。每个主机与目标组合分别记录 `host`、`target`、`flavor`、`version` 和小写十六进制 `sha256`。未固定的组合沿用原有选择顺序。文件中不能指定程序路径或下载地址。

```sh
cpx compiler pin --offline
cpx compiler info --json
cpx build --offline
```

遇到 `TOOLCHAIN_MISMATCH` 时，先核对 `compiler info` 中的工程要求和当前选择。可切换到匹配的发行程序或更新本机绑定。确认需要升级时，重新运行 `compiler pin`，检查差异再提交。`compiler unpin --target <目标>` 只移除当前主机对应的一项。`compiler unbind` 只解除本机绑定。

本机 GCC 和 Clang 的摘要包含驱动路径，同一版本安装在不同路径可能产生不同摘要。需要在多台机器重放时，可优先固定发行工具链。工具链约束与依赖锁 `cpx.lock` 分开维护。

<a id="cross-compilation"></a>

## 轻量版与交叉编译

完整的 `cpx-windows-amd64.exe` 和 `cpx-linux-amd64` 可直接离线构建本机程序。轻量版 `cpx-light-windows-amd64.exe` 和 `cpx-light-linux-amd64` 内含校验索引。首次使用默认编译器时，需要下表中的本机包。已安装并校验的工具链可由两种程序复用。也可以在轻量版中[选择本机编译器](#local-compiler)。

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

<a id="msvc"></a>

## Windows MSVC ABI 目标

Windows x64 可选择 `x86_64-pc-windows-msvc`。默认使用 Visual Studio 中的 LLVM。也可以通过 `cpx compiler bind msvc` 选用原生 `cl.exe`、`lib.exe` 和 `link.exe`。cpx 一并校验 MSVC 库和 Windows SDK，编译与链接继续在 AppContainer 中运行。

已有 `[workspace]` 时，将下例的目标行追加到 `resolve-targets`，保留原有组合。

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

<a id="timings"></a>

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

服务按用户、版本系列和缓存目录隔离。每次构建重新检查输入，按文件内容复用预处理结果。`headers_reused` 是进程启动以来的累计复用次数。断开客户端会请求取消对应构建，`daemon stop` 会等待已接收的构建结束。个人版只使用本机动作缓存，团队共享功能在独立的 Team 版本中维护。
