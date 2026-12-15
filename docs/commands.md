# 命令速查

[cpx 首页](../README.md) · [第一个工程](../README.md#quick-start) · [迁移旧项目](migration.md)

示例假设 `cpx` 在 `PATH` 中。沿用入门页的完整路径时，在 PowerShell 中把命令开头的 `cpx` 换为 `& $cpx`，在 Linux 中换为 `"$cpx"`。方括号表示可选项，尖括号表示要替换的值。

[创建与构建](#build) · [依赖与锁文件](#dependencies) · [环境与工具链](#toolchains) · [分发与注册表](#distribution) · [诊断与清理](#diagnostics) · [按错误码排查](#troubleshooting)

<a id="build"></a>

## 创建与构建

`cpx -h` 按任务分组列出命令。`cpx <命令> -h` 显示精简用法，`cpx <命令> --help` 或 `cpx help <命令> [子命令]` 显示详细说明。默认仅在终端使用颜色。可用 `NO_COLOR`、`CLICOLOR_FORCE` 或 `--color` 调整，`TERM=dumb` 关闭自动着色。

| 任务 | 命令或路径 |
| --- | --- |
| 在当前目录或新目录初始化工程 | `cpx init`、`cpx init hello` 或 `cpx init --lib`。默认递归收集 `src/**/*.cpp` |
| 创建 C 动态库或工作区 | `cpx init math --c --edition c17 --shared` 或 `cpx init suite --workspace` |
| 创建单文件脚本 | `cpx init --script demo.cpp`，可在源码里[声明依赖](build.md#scripts) |
| 直接运行单个 C/C++ 文件 | `cpx run demo.cpp` 或 `cpx run --with fmt demo.cpp -- arg1` |
| 选择目标和配置 | `cpx build 包名/目标名 --release`（默认 `debug`，构建成功后自动维护 `compile_commands.json`，可用 `--no-ide` 关闭） |
| 直接构建 CMake 工程 | 在工程根运行 `cpx build`。同时有 `cpx.toml` 时用 `cpx build --cmake` |
| 选择锁文件中的特性组合 | `cpx build --locked --features threading --condition mode=fast`。`--no-default-features` 关闭默认特性 |
| 限制并行编译与输出详细度 | `cpx build -j 4`。`-v` 显示缓存命中动作，`-q` 关闭状态摘要。`--color auto\|always\|never` 控制着色 |
| 运行测试组 | `cpx test --jobs 4 --timeout 30s`。`--fail-fast` 在首次失败后停止，`--no-run` 只构建 |
| 传递程序参数 | `cpx run app -- ./input.json`（程序继承调用目录） |
| 构建和运行可移植程序 | `cpx run --env-name portable`、`cpx run ./guide.wasm` |

`build`、`sync`、`test`、`run` 与 `export` 可用一个位置参数选择目标，并可用 `--release` 选择发布配置。`cpx build "app/*"`、`cpx test "app/*"`、`cpx tree "app/*"` 选择成员 `app` 的全部适用目标。

在虚拟工作区的成员目录里，`add`、`remove`、`build`、`sync`、`run`、`test`、`tree` 和 SDK 导出默认选择当前成员。用 `cpx test --workspace-package app` 或 `cpx test "app/*"` 只运行 `app` 的测试。

<a id="dependencies"></a>

## 依赖与锁文件

| 任务 | 命令或路径 |
| --- | --- |
| 添加或更新直接依赖 | `cpx add fmt "zlib>=1.3"`，也可用 `-p app` 指定成员 |
| 添加条件依赖 | `cpx add zlib --when os=linux`。重复传入 `--when` 可按键组合条件 |
| 批量移除直接依赖 | `cpx remove fmt zstd`（或 `-p app`、`--dev`、`--script demo.cpp`） |
| 生成、校验或升级锁文件 | `cpx lock`、`cpx lock --check`、`cpx lock -P fmt -P zlib`、`cpx lock --upgrade`（`-U`） |
| 查看或反查依赖树 | `cpx tree`、`cpx tree --depth 2`、`cpx tree --invert`、`cpx tree fmt` |
| 在本地查库 | `cpx search fmt --offline`、`cpx info cpx/fmt --offline --json` |
| 检查依赖能否离线构建 | `cpx lock --check --offline` 检查锁文件，再用 `cpx build --frozen` 实际构建。详见[离线构建](dependencies.md#lock-options) |

**注意参数大小写。** `add`、`remove` 用 `-p app` 选择工作区成员。`build`、`run` 和 `test` 用 `-p release` 选择构建配置。`lock -P fmt` 只指定要升级的包，可以重复使用 `-P`。

`add` 和 `remove` 都支持一次处理多个依赖。重复添加同名依赖会更新约束、特性或来源。整批求解成功后才写入成员清单与根锁文件，任一项失败时保留原文件。

`cpx add cpx/fmt` 将选中的版本写成兼容约束（如 `^12.2.0`），以简洁行内表插入 `[dependencies]` 节下。显式写 `"cpx/fmt@*"` 可保留通配约束，也支持 `"cpx/fmt>=12.0"`、`cpx/fmt==12.2.0` 写法。

执行 `cpx add --dev 包名` 将依赖写入 `[dev-dependencies]`。只有该成员自己的 `test` 目标可用这些依赖。

在工作区根的 `[workspace.dependencies]` 中声明 `fmt = { registry = "cpx", version = "^12.2.0" }`，成员可在自己的依赖表中写 `fmt = { workspace = true }`。

<a id="toolchains"></a>

## 环境与工具链

| 任务 | 命令或路径 |
| --- | --- |
| 准备命名环境 | `cpx venv --name ci`、`cpx env check --env-name ci --offline` |
| 为 CMake、Make 和 IDE 准备虚拟环境 | `cpx venv`、`cpx env info`、`cpx exec -- <命令>` |
| 同步依赖与 IDE 编译数据库 | `cpx sync` 构建依赖并更新 `.cpx/ide/compile_commands.json` 和 `debug-maps.json`。只刷新 IDE 数据时用 `cpx sync --ide-only` |
| 完整复核工具链 | `cpx sync --ide-only --verify-toolchain` |
| 列出、自动绑定本机编译器 | `cpx compiler list`、`cpx compiler bind` |
| 查看、解除当前工程的绑定 | `cpx compiler info`、`cpx compiler unbind` |
| 临时选择编译器 | `cpx build --compiler auto`、`cpx run --compiler default` |
| 预热工具链、配置 IDE | `cpx compiler prepare --offline`、`cpx compiler configure` |
| 强制自检、恢复工具链 | `cpx compiler check`、`cpx compiler repair --offline` |
| 固定当前主机与目标的版本和摘要 | `cpx compiler pin`，用 `cpx compiler unpin` 解除 |
| 查看耗时、使用本机常驻服务 | `cpx build --timings`、`cpx daemon start`、`cpx build --daemon`、`cpx daemon stop` |

环境的选择规则见[项目环境](environments.md)。本机绑定和版本固定见[编译器与交叉编译](toolchains.md)。

<a id="distribution"></a>

## 分发与注册表

| 任务 | 命令或路径 |
| --- | --- |
| 交付应用 | `cpx build app --release --bundle --sbom` |
| 导出库及 CMake 桥接 | `cpx export -o ../sdk --cmake --sbom --locked` |
| 为断网机器准备离线依赖镜像 | `cpx export --offline-mirror ../hello-offline.zip`。离线机器用 `cpx build --locked --offline --registry-dir ../hello-offline.zip` |
| 查询和校验注册表 | `cpx registry list [包名]`、`cpx registry verify` |
| 写入旧版离线镜像 | `cpx registry publish local --recipe ./recipe --source ./source --registry-dir ./mirror` |
| 生成可签名的静态稀疏注册表 | `cpx registry pack ./recipe --source ./source --registry-dir ./site` |
| 为当前工程制作配方 | `cpx package`，详见[从原生项目制包](registry.md#package-project) |

`cpx registry list --registry-dir ../cpx-offline-registry.zip --json` 可在工程外查询包、版本、修订、特性和支持条件。`cpx registry verify` 校验当前索引、历史快照和引用的材料。

交付应用时选择 [`--bundle`](sdk.md#bundle)。给另一个 C/C++ 项目链接时[导出库](sdk.md#export)。给离线机器重建工程时[导出依赖镜像](dependencies.md#offline-mirror)。

<a id="diagnostics"></a>

## 诊断与清理

| 任务 | 命令或路径 |
| --- | --- |
| 检查重编译原因 | `cpx explain 包名 --release`，可加 `--target` 筛选三元组 |
| 清理构建视图和 IDE 输出，或清理分发目录 | `cpx clean` 或 `cpx clean --dist` |
| 管理全局缓存 | `cpx cache dir`、`cpx cache prune --dry-run --max-age 30d`、`cpx cache clean --dry-run` |
| 查看版本、许可与 Shell 补全 | `cpx version`（`-V`/`--version`）、`cpx --licenses`、`cpx generate-shell-completion powershell\|bash\|zsh\|fish` |
| 在脚本和 CI 中读取结果 | `cpx build --json --diagnostic-format=json`。`test`、`tree`、`lock`、`sync`、`export` 和 `explain` 也支持 `--json` |

`cpx clean` 默认只清理项目的构建视图、工作目录和 IDE 输出，保留 `cpx.lock`、虚拟环境和 `.cpx/dist/`。`--dist` 只清理分发目录，`--env` 只清理选中的工程环境。

全局缓存可能被多个项目共用。先用 `cpx cache dir` 确认位置，接着用 `--dry-run` 查看影响范围。`prune` 按条件回收，`clean` 清空缓存。离线使用时，先保存重建所需的[镜像和工具链](dependencies.md#offline-mirror)。

<a id="troubleshooting"></a>

## 按错误码排查

加 `--diagnostic-format=json` 可在标准错误流读取 `code`、`detail` 和可选的 `hint`。退出码 2 常见于参数、清单、锁或目标选择错误，3 表示缺少材料或下载失败，4 表示完整性或信任检查失败，5 常见于编译、执行或测试失败。

| 错误码 | 处理方法 |
| --- | --- |
| `LOCK_STALE` | 用 `cpx lock --dry-run --offline --json` 看差异。确认清单改动后运行 `cpx lock`，再用 `cpx lock --check` 核对 |
| `LOCK_SOLUTION_MISSING` | 核对 `workspace.resolve-targets` 是否包含当前宿主、目标、特性和条件，补全后重新运行 `cpx lock` |
| `OFFLINE_OBJECT_MISSING` | 指向与锁匹配的 `--registry-dir`。有网络且已配置来源时，可运行 `cpx fetch --locked` 补齐缺件 |
| `COMPILER_BINDING_STALE` | 依次运行 `cpx compiler info` 和 `cpx compiler list`，检查路径、版本，再[重新绑定](toolchains.md#local-compiler) |
| `TOOLCHAIN_MISSING` | 核对主机平台和[工具链包](toolchains.md#cross-compilation)。若提示 `CPX_WASI_SDK`，请准备[对应宿主的 SDK 归档](wasm.md) |
| `CMAKE_UNSUPPORTED` | 按诊断的文件和行号查找不支持的语法。使用 `find_package()` 等功能时，改用[外部 CMake](environments.md#external-cmake) |
| `ENV_NOT_FOUND`、`ENV_CORRUPT` | 缺少环境时用 `cpx venv` 创建。已有环境损坏时用 `cpx env repair --verify` 复核并重建 |
| `ENV_UNOWNED`、`ENV_BUSY` | 先备份并移出未登记的文件，或关闭正在使用环境的进程，再重试 |
| `WORKSPACE_BUSY`、`WORKSPACE_TRANSACTION_PENDING` | 等待使用同一工作区或缓存的其他进程退出。事务中断时运行 `cpx lock` 恢复 |
| `CACHE_FAILED` | 若 `cache clean` 提示 `unrecognized cache entry`，先用 `cpx cache dir` 核对路径。3.0.0-dev.15 不识别[单文件脚本](build.md#scripts)生成的 `scripts/`。可用 `cpx cache prune --dry-run --max-age 30d` 预览可回收项，确认后去掉 `--dry-run`。保留来源不明的文件 |
| `PREBUILT_INCOMPATIBLE`、`PREBUILT_VARIANT_MISSING` | 核对 [SDK 的目标和 ABI](sdk.md#prebuilt-policy)。配方已固定源码时可选 `--prebuilt=never` |
| `INTEGRITY_FAILURE`、`ARTIFACT_UNTRUSTED` | 先核对来源、摘要和信任公钥。重新取得匹配的配方、归档或[签名](registry.md#signing)后再构建 |
