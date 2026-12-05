# cpx

cpx 是面向原生 C 和 C++ 工程的包管理与构建工具。每个平台各有一个可执行文件，内含编译器、链接器、归档器和目标系统头文件。第一次构建会将工具链解包到当前用户的缓存。创建和构建示例工程只需操作系统、对应文件和用户可写的磁盘空间。第三方库可从本地镜像导入，或从[配置的 HTTPS 注册表](#online-registry)下载。

当前源码对应 **1.2.0 开发版**。工程清单沿用格式 1。新写入的 `cpx.lock` 使用格式 2，复用同一矩阵中相同的非空依赖边表。Windows x64 使用 LLVM-MinGW 和 UCRT。Linux x86_64 与 macOS ARM64 使用 Zig 的 Clang 驱动。各平台的实测环境、部署基线和验收结果见[版本记录](CHANGELOG.md)。

已有候选标签为 `v1.1.0-rc.1`，对应的文件、精选离线套件和校验清单位于 `dist/1.1.0/`。Git 跟踪源码、配方和发行配置。[Windows x64](dist/1.1.0/cpx-windows-amd64.exe) · [Linux x86_64](dist/1.1.0/cpx-linux-amd64) · [macOS ARM64](dist/1.1.0/cpx-darwin-arm64) · [精选离线套件](dist/1.1.0/cpx-offline-registry.zip) · [SHA-256](dist/1.1.0/SHA256SUMS)

## 构建第一个工程

Windows 在存放发行文件的目录中打开 PowerShell。下列命令使用同一个单文件，可直接粘贴。

```powershell
$cpx = (Resolve-Path .\cpx-windows-amd64.exe).Path
& $cpx new hello
Set-Location hello
& $cpx run
```

最后一条命令输出 `Hello from hello!`。可继续执行 `& $cpx test` 运行模板中的测试。如要试用静态库模板，从上级目录执行 `& $cpx new greeter --lib`，进入 `greeter` 后运行 `& $cpx test`。

构建进度默认写入标准错误流。Windows PowerShell 5.1 脚本若将 `$ErrorActionPreference` 设为 `'Stop'` 并用 `2>&1` 合并输出流，进度行可能使脚本停止。可用 `& $cpx run -q` 关闭进度，或用 `2> run.stderr.log` 单独保存错误流，再检查 `$LASTEXITCODE`。

Linux 在存放发行文件的目录执行以下命令。macOS ARM64 候选文件名为 `cpx-darwin-arm64`。1.2.0 开发版已交叉构建 macOS ARM64，真机运行待验。[版本记录](CHANGELOG.md)

```sh
chmod +x ./cpx-linux-amd64
cpx="$PWD/cpx-linux-amd64"
"$cpx" new hello
cd hello
"$cpx" run
```

首次运行时，`run` 会解析依赖、生成 `cpx.lock`、构建并启动程序。模板在三个原生平台各有一个程序目标和一个测试目标，锁文件共记录六个解。将源码、`cpx.toml` 和 `cpx.lock` 复制到另一受支持平台后，可用当地的 `cpx run --frozen` 重放有效的锁。

cpx 可用 `--frozen` 重放格式 1 的锁文件，保留文件的原始字节。要主动升级到格式 2，运行 `cpx build --lock-only`。仍需使用 0.5.0 或旧版 cpx 时，请保留对应工程的格式 1 锁文件。

<a id="online-registry"></a>

## 下载第三方库并离线构建

配置 HTTPS 注册表后，`cpx add` 会下载缺失的依赖，`cpx build` 会补齐当前构建所需的材料。以下步骤使用从当前源码构建的 1.2.0 开发版。已有的 `v1.1.0-rc.1` 候选版可继续使用[精选离线 ZIP](#使用精选依赖)。

### 配置注册表并构建

先用 `cpx new hello` 创建工程并进入 `hello`。在工程根的 `cpx.toml` 末尾加上以下表。将示例地址替换为你有权使用的注册表地址，注册表名须与服务端 `config.json` 中的 `name` 一致。下面假设服务端注册表名为 `demo`，其中已有 `fmt` 配方。

```toml
[registries.demo]
kind = "sparse"
url = "https://packages.example.com/cpx"
```

可从相同的注册表查询包名、版本、配方修订、特性和支持条件。`cpx tree --registry` 查询包列表，指定包名时只查询对应包。项目配置写好后，在工程根运行以下命令。

```sh
cpx tree --registry fmt
cpx add demo/fmt
cpx build
```

`cpx add demo/fmt` 把依赖写入 `cpx.toml`，并将版本、配方及源码摘要写入 `cpx.lock`。可将下节的 fmt 示例写入 `src/main.cpp`，再运行 `cpx run` 检查程序输出。下载进度写到标准错误流，可用 `-q`、`--json` 或 `--diagnostic-format=json` 关闭。

### 导出 ZIP 并在空缓存中重放

在联网机器上，从工程根导出当前锁中全部解所需的注册表材料。用 `.zip` 后缀生成 ZIP，用目录名生成目录。

```sh
cpx build --export-offline ../hello-offline.zip
```

把工程源码、`cpx.toml`、`cpx.lock`、所用的工作区补丁或本地包，以及 ZIP 复制到离线机器。目标平台须有对应的锁定解，并使用支持这些锁字段的 cpx。假设 ZIP 放在工程上级目录，在离线机器的工程根运行以下命令。`../hello-empty-cache` 应是一个尚未使用的缓存路径。

```sh
cpx build --frozen --registry-dir ../hello-offline.zip --cache-dir ../hello-empty-cache
```

`--export-offline` 包含锁中依赖的配方、源码和重放所需的注册表信息。ZIP 内的 `.cpx-mirror.json` 记录每个文件的 SHA-256。应用分发用 `--bundle`，库安装前缀用 `--export`。离线镜像独立于这两种交付物。

验证某个工程的离线交付，可以在空缓存中执行 `cpx build --frozen --registry-dir offline.zip`。历史格式的锁需要其原始索引快照，导出会逐字节保留该快照，并只复制锁选中的版本。`tree --registry --verify` 会检查快照中列出的所有版本，适合校验保存了全部历史材料的注册表。

### 联网选项与配置来源

| 调用方式 | 获取规则 |
| --- | --- |
| 未配置在线注册表 | 依赖查询和构建只读本地输入，网络请求为零 |
| 已配置在线注册表 | `add`、`remove`、`build`、`run`、`test`、`tree` 按需刷新索引和获取缺件。`--fetch` 可显式请求补件 |
| `--frozen` | 严格离线并保留现有锁文件。缺少锁定对象时报告 `OFFLINE_OBJECT_MISSING` |
| `--frozen --fetch` | 只可下载锁定 SHA-256 对应的缺件，索引和锁文件保持原样。可用 `cpx build --lock-only --frozen --fetch` 补齐完整矩阵 |

`add` 和 `remove` 会编辑锁文件，因此只能在非冻结模式下运行。`cpx tree --registry --frozen` 只查询本地目录或缓存。离线导出始终使用现有锁，默认允许在线补件。导出也可加 `--frozen` 强制离线。

`--registry-dir` 优先于 `CPX_REGISTRY_DIR`，两者都指向本地目录或 ZIP。联网配置先加载用户配置目录下的 `cpx/registries.toml`，再用工程根 `cpx.toml` 的 `[registries]` 和 `[mirrors]` 覆盖同名条目。`CPX_REGISTRY_CONFIG` 指定的配置文件优先于工程清单。`CPX_MIRROR` 可用 `源前缀=镜像前缀` 覆盖同一条重写规则。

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

fmt 和 nlohmann-json 的第 2 次配方修订声明最低标准为 C++11。若工程使用 C++17，可在 `[package]` 声明 `edition = "c++17"`，并在所用配置（如 `[profiles.debug]`）指定 `cxx-standard = "c++17"`。新版精选 ZIP 也含 0.1.0 锁文件需要的原快照和配方。

## 常用操作

`cpx`、`cpx --help` 和 `cpx -h` 列出全部 8 个命令，分别是 `new`、`add`、`remove`、`tree`、`build`、`run`、`test` 和 `clean`。用 `cpx build --help` 查看单条命令的参数。

| 任务 | 命令或路径 |
| --- | --- |
| 在当前目录创建工程 | `cpx new` 或 `cpx new --lib`。cpx 会检查并保留已有文件 |
| 创建 C 工程或工作区 | `cpx new math --workspace --c --edition c17 --shared`。静态库用 `--lib`，纯头文件库用 `--header-only`；默认生成 C++20 应用 |
| 选择目标和配置 | `cpx build 包名/目标名 --release`。默认配置为 `debug` |
| 选择锁文件中的特性组合 | `cpx build --frozen --features threading --condition mode=fast`。可重复指定不同的 `--condition`，用 `--no-default-features` 关闭默认特性 |
| 添加工作区成员的本地依赖 | `cpx add util -p app --path ../util --public --features small`。本地路径相对于所选成员 |
| 批量移除直接依赖 | `cpx remove fmt zstd -p app`。同一事务更新成员清单和工作区锁文件 |
| 查看依赖关系 | `cpx tree` 按根目标展开依赖。用 `cpx tree fmt` 查看 fmt 的引入路径、版本约束和特性 |
| 查询注册表中的包 | `cpx tree --registry fmt`。可用 `--registry-dir` 指定本地镜像 |
| 为断网机器准备依赖 | `cpx build --export-offline ../hello-offline.zip`。在目标机器用 `cpx build --frozen --registry-dir ../hello-offline.zip` 重放 |
| 限制并行编译 | `cpx build -j 4` 或 `cpx build --jobs 4`。不指定时按可用逻辑 CPU 数调度 |
| 查看或关闭进度 | 默认在标准错误流显示实际执行的动作和缓存命中数。`-v` 列出命中动作，`-q` 关闭构建进度。程序和测试仍能输出到终端 |
| 运行测试组 | `cpx test --jobs 4 --timeout 30s` 并发运行测试，按包和目标名输出各自耗时。默认串行。`--fail-fast` 在首次失败后停止派发，`--no-run` 只构建 |
| 传递程序参数 | 在子目录执行 `cpx run app -- ./input.json`，程序从调用目录读取文件。测试程序在所属包目录运行 |
| 交付应用 | `cpx build app --release --bundle --sbom`。复制整个 `.cpx/dist/<三元组>/release/app/`，其中包含入口、运行依赖、资源、许可、`bundle.json` 和可选的 SPDX 清单 |
| 导出库及安装清单 | `cpx build --frozen --export ../sdk`。可在 `build` 后写根目标名 |
| 接入编辑器和调试器 | `cpx build --compile-commands` 在 `.cpx/ide/` 生成 `compile_commands.json` 和 `debug-maps.json`。向 clangd 指定 `--compile-commands-dir=.cpx/ide`，按后者配置 LLDB 或 GDB 的源码路径映射 |
| 检查重编译原因 | `cpx build 包名 --explain --release`，可加 `--target` 筛选三元组。有本地构建记录时可查看动作键、命中情况以及参数、环境或搜索路径的变化 |
| 清理工程生成文件 | `cpx clean` 清理当前工程的构建视图、临时工作目录和 IDE 输出。分发目录和共享缓存可继续使用 |
| 只清理分发目录 | `cpx clean --dist`。1.0.0 生成的旧布局也在该目录中 |
| 查看可回收缓存 | `cpx clean --cache --dry-run --max-age 30d`。核对结果后运行 `cpx clean --cache --max-age 30d` |
| 清空专用缓存 | `cpx clean --purge-cache --cache-dir ./cpx-cache --dry-run` 预演。去掉 `--dry-run` 后清除该缓存中的工具链、源码、注册表和构建动作。用 `--cache-dir` 定位专用缓存 |
| 完整复核工具链 | `cpx build --compile-commands --verify-toolchain`。按内嵌载荷检查工具、头文件、库以及额外或缺失的文件 |
| 查看版本与管理器的第三方许可 | `cpx --version`（或 `cpx -V`）和 `cpx --licenses` |
| 在脚本中判断失败原因 | `cpx build --frozen --diagnostic-format=json` 将错误码、命令和原因写入标准错误流。也可将该选项放在命令前。子进程失败时附带退出状态 |
| 在 CI 中读取结果 | `cpx build --json`、`cpx tree --json`、`cpx test --json` 将结果写入标准输出。可另加 `--diagnostic-format=json` 保留结构化错误和原有退出码 |

`add` 和 `remove` 都可以一次处理多个直接依赖。整批求解成功后才提交成员清单与根锁文件，任一项失败时保留原文件。`add` 的 `--public`、`--optional` 和 `--features` 作用于本批全部依赖。`--path` 每次只添加一个依赖。

`cpx add curated/fmt` 将选中的版本写成兼容约束，例如 `^12.2.0`。显式写 `curated/fmt@*` 可保留通配约束。用 `cpx add --update 'curated/fmt@^12.2.0'` 更新已有声明。按当前注册表的候选更新锁文件时，运行 `cpx build --lock-only --upgrade-pkg fmt`，或用 `--upgrade` 更新所有包。

执行 `cpx add --dev 包名` 将依赖写入 `[dev-dependencies]`，在多包工作区用 `-p app` 选择成员。只有该成员自己的 `test` 目标可用这些依赖。程序、库和下游包的测试均不继承它们，即使下游选择了同包的多个库组件。用 `cpx test --workspace-package app` 只运行 `app` 的测试。

在工作区根的 `[workspace.dependencies]` 中声明 `fmt = { registry = "curated", version = "^12.2.0" }`，成员可在自己的依赖表中写 `fmt = { workspace = true }`。根表里的相对路径以工作区根为基准。

`cpx tree --registry --registry-dir ../cpx-offline-registry.zip --json` 可在工程外查询包、版本、修订、特性和支持条件。`--verify` 校验当前索引、历史快照和引用的材料。

`build`、`test` 和 `run` 可用一个位置参数选择目标，并可用 `--release` 选择发布配置。该选项等价于 `--profile release`。显式使用 `--profile` 时省略 `--release`。

在 1.2.0 开发版中，`cpx build "app/*"`、`cpx test "app/*"` 和 `cpx tree "app/*"` 分别在成员 `app` 内选择构建目标、测试目标和依赖树。`cpx run "app/*"` 要求该成员只有一个符合条件的程序目标。保留引号，避免 shell 展开星号。

`--frozen` 要求现有锁文件与本次请求匹配，并按原样保留锁文件。单独生成锁文件可运行 `cpx build --lock-only`，加上 `--frozen` 可校验完整矩阵。只需准备和构建依赖时，运行 `cpx build --deps-only`。

1.2.0 开发版用 Windows AppContainer、Linux seccomp 或 macOS Seatbelt 约束工具进程的网络访问。该约束用于编译、链接、归档和配置探针。`run` 和 `test` 启动的项目程序按运行环境的网络策略执行。[工具进程隔离](DESIGN.md#storage)

`--project` 指定工程目录或清单。`--cache-dir` 覆盖 `CPX_CACHE_DIR` 和系统默认用户缓存。`--registry-dir` 覆盖 `CPX_REGISTRY_DIR`。工作区生成文件位于 `.cpx/`。

Windows 上，普通用户可用 PowerShell 5.1 的 `Remove-Item -LiteralPath $cache -Recurse -Force` 删除 0.2.1 新建的闲置缓存，`$cache` 指向专用缓存目录。清理 0.2.0 遗留的受保护源码，或上次删除只完成了一部分时，使用上表的 `cpx clean --purge-cache`。该命令保留缓存根目录，活动命令占用缓存时返回 `WORKSPACE_BUSY` 和退出码 2。

`-t` 选择目标三元组。构建类命令的 `-p` 选择配置，`add` 和 `remove` 的 `-p` 选择包。向应用透传参数时写在 `--` 之后，例如 `cpx run hello -- --quiet`。

## 从 0.7.0 迁移脚本

升级到 1.0.0 前，请按下表改写旧脚本。已移除的命令、别名和选项会返回 `USAGE`，退出码为 2。

| 0.7.0 | 1.0.0 |
| --- | --- |
| `cpx init [目录]` | 进入要初始化的目录，运行 `cpx new` |
| `cpx why 包名` | `cpx tree 包名` |
| `cpx resolve` | `cpx build --lock-only`。处理完整矩阵，省略目标、特性、条件和配置筛选 |
| `cpx install`、`cpx sync` | 分别改用 `cpx build --deps-only` 和 `cpx build --compile-commands` |
| `cpx export [目标] --output 目录` | `cpx build [目标] --export 目录`。原脚本使用默认路径时，补上输出目录 |
| `cpx abi-explain 包名` | `cpx build 包名 --explain` |
| `cpx gc`、`cpx gc --purge-cache` | 分别改用 `cpx clean --cache` 和 `cpx clean --purge-cache`。清空时用 `--cache-dir` 指定缓存，省略 `--project` 和 `--max-age` |
| `cpx help`、`cpx help 命令` | 分别改用 `cpx --help` 和 `cpx 命令 --help` |
| `cpx version`、`cpx licenses` | 分别改用 `cpx --version` 和 `cpx --licenses` |
| `b`、`r`、`t`、`rm` | 分别改用 `build`、`run`、`test` 和 `remove` |
| `--locked`、`--name 目标` | 分别改用 `--frozen` 和位置参数 `目标` |
| `--offline`、`new --bin`、`add/remove --profile 配置` | 删除这些选项。1.0.0 默认离线，1.2.0 开发版在配置在线注册表后可联网。`new` 默认创建应用工程。添加和移除依赖按整个矩阵求解 |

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

运行 `cpx build --lock-only` 锁定所有声明行，再运行 `cpx build --frozen --features threading --condition mode=fast` 选择第二行。要保留同一组附加特性并关闭默认特性，在矩阵中另声明 `root-features = ["threading"]` 并传入 `--no-default-features`。

1.2.0 开发版的 `build`、`test`、`run` 和 `tree` 支持 `--all-features`。例如 `cpx tree "app/*" --all-features` 启用成员 `app` 声明的全部根特性。可加 `--no-default-features` 关闭默认特性的自动启用，互斥规则仍生效。未登记的组合可在已有的主机与目标配对上临时求解，原锁文件保留原字节。加 `--frozen` 时须有匹配的矩阵行和锁定解。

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

Windows 的 LLVM-MinGW 载荷支持 ASan、UBSan 及二者组合。选择 ASan 时，应用分发目录会包含对应的运行时 DLL。Linux 与 macOS 的 Zig 载荷支持显式 UBSan。Linux 上，违规的程序可能直接触发 trap。两者均缺少 ASan 运行库。Linux 支持 ThinLTO 和完整 LTO，macOS 的内置链接器无法链接 LTO 产物。C ABI 核验需要原生对象，因此启用 C ABI 契约的目标与 LTO 的组合会在规划时报告原因。

同包库用 `dependencies = ["core"]` 作为私有链接，或在数组内写 `{name = "core", public = true}` 继续传递该库的公开头目录和宏。`.S` 由预处理汇编器处理，`.s` 按普通汇编处理。对于汇编器自己的包含指令，cpx 每次重新汇编，再按实际对象内容复用下游归档和链接动作。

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

### 在 macOS 使用 Objective-C

在 macOS 目标的 `sources` 中加入 `.m` 或 `.mm` 文件。cpx 分别按 Objective-C 和 Objective-C++ 编译，`.mm` 沿用目标的 C++ 标准设置。跨平台库可把这两种源码放在 `when = { os = "macos" }` 的平台分支。最终链接若需要解析 Objective-C 运行库符号，工具链载荷必须提供对应入口。缺件时构建返回 `TARGET_RESOURCE_MISSING`。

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
cpx tree --registry --publish local --recipe ./recipe --source ./source --registry-dir ./mirror
cpx tree --registry --verify --registry-dir ./mirror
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
"curated/zlib" = [{ path = "patches/fix.patch", sha256 = "<补丁文件的 SHA-256>" }]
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

`kind = "compile"` 接受 `code`，其内容是一段可独立编译的 C 或 C++ 翻译单元。默认语言为 C，可用 `language = "c++"` 切换。探针只编译或链接，结果来自发行文件中的目标工具链。锁定依赖后，可用 `cpx build --compile-commands --frozen` 准备配置头，在首次完整构建之前接入编辑器。要让消费方包含这个头，在 `[targets.configure]` 中设 `public = true`。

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

## 导出库与安装清单

在含有库目标或库依赖的工程中运行以下命令。可在 `build` 后写 `包名/目标名` 选择根目标。选择应用时，cpx 导出该应用依赖的库。

```sh
cpx build --frozen --export ../sdk
```

用 `--export` 指定输出目录。命令在标准输出打印安装前缀 `<输出目录>/<内容摘要>` 的绝对路径。每个前缀包含所选库的公开头文件、链接和运行文件、许可，以及 cpx 的 `share/cpx/install.json`。

安装清单记录目标三元组、构建配置、工具链和各库的接口。文件路径相对于安装前缀，复制命令打印的整个目录即可搬移。内容变化会生成新前缀。将依赖用于其他 cpx 工程时，在工程清单中声明本地包路径或注册表依赖，由 cpx 按该工程的锁定配置构建。

1.2.0 开发版还导出格式 1 的 `share/cpx/build-receipt.json`。收据以 `install_sha256` 绑定安装清单，记录动作的参数、设置、逻辑路径，以及生成头文件的摘要和探针结果。实际缓存键 `ActionKey` 与命中情况通过 `cpx build 包名 --explain` 查询。

使用 `--export ../sdk --sbom` 时，软件物料清单位于前缀的 `share/cpx/sbom.spdx.json`；`--bundle --sbom` 将它写到应用分发目录根。清单采用 SPDX 2.3 JSON，可核对构建用到的包、工具链、补丁和许可文件。没有可靠许可证表达式的项标记为 `NOASSERTION`。[SPDX 2.3 规范](https://spdx.github.io/spdx-spec/v2.3/)

## 从源码重建发行文件

本节供维护者制作发行文件。Python 和 Go 只用于制作阶段。以下命令从仓库根目录执行，使用 Python 3.11 或更高版本。在 Windows 的 PowerShell 中可将 `python3` 换为 `py -3`。引导脚本安装到项目私有目录，发行构建固定使用 Go 1.27.4。

```sh
python3 scripts/bootstrap_go.py
./.bootstrap/go/bin/go mod download
./.bootstrap/go/bin/go mod verify
python3 scripts/fetch_posix.py all
python3 scripts/package.py --platform windows-amd64 --fetch-windows --prepare
python3 scripts/make_registry.py --fetch
python3 scripts/package.py
```

上游工具归档位于 `.bootstrap/`。上述命令读取 `internal/version/VERSION`，将三个单文件、离线 ZIP 和 `SHA256SUMS` 放在对应的 `dist/<软件版本>/`。可用 `--platform windows-amd64`、`--platform linux-amd64` 或 `--platform darwin-arm64` 单独打包。Linux 私有共享运行库的固定副本位于 `release/runtime/linux-amd64/`，在 Linux x86_64 上执行 `python3 scripts/fetch_posix.py linux-amd64 --build-linux-runtime` 可从同一份 Zig 源材料重建。

制作脚本使用 `go.mod` 固定版本的纯 Go Zstandard 编码器。工具链原始归档、精选源码和 Go 模块备齐后，可断网重复制作。Windows 上引导得到的 Go 位于 `.bootstrap/go/bin/go.exe`。

常规 CI 在三个平台运行 `go mod verify`、`go vet ./...` 和 `go build ./cmd/cpx`，随后创建工程、离线求解并重放锁文件。发行 CI 在 Linux 的隔离环境验证批量添加依赖、原生构建和库导出，在 Windows 和 macOS 的对应主机上用单文件创建 C17 工程、冻结构建、生成 IDE 文件和 SPDX、运行程序与测试。本地 Go 测试使用 `go test -race -count=1 ./...`，竞态检测需要支持 cgo 的编译器。
