# cpx

cpx 是面向原生 C 和 C++ 工程的离线包管理与构建工具。每个平台各有一个可执行文件，内含编译器、链接器、归档器和目标系统头文件。第一次构建会将工具链解包到当前用户的缓存。创建和构建示例工程只需操作系统、对应文件和用户可写的磁盘空间。

当前软件版本为 **1.0.0**。工程清单沿用格式 1。新写入的 `cpx.lock` 使用格式 2，复用同一矩阵中相同的非空依赖边表。Windows x64 使用 LLVM-MinGW 和 UCRT。Linux x86_64 与 macOS ARM64 使用 Zig 的 Clang 驱动。各平台的实测环境、部署基线和验收结果见[版本记录](CHANGELOG.md)。

制作脚本将三个平台的发行候选、同版精选离线套件和校验清单存入 `dist/1.0.0/`。Git 跟踪源码、配方和发行配置。早期工作区在 `dist/` 顶层保留的文件属于 0.1.0。[Windows x64](dist/1.0.0/cpx-windows-amd64.exe) · [Linux x86_64](dist/1.0.0/cpx-linux-amd64) · [macOS ARM64](dist/1.0.0/cpx-darwin-arm64) · [精选离线套件](dist/1.0.0/cpx-offline-registry.zip) · [SHA-256](dist/1.0.0/SHA256SUMS)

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

Linux 在存放发行文件的目录执行以下命令。macOS ARM64 候选文件名为 `cpx-darwin-arm64`，其验证状态见版本记录。

```sh
chmod +x ./cpx-linux-amd64
cpx="$PWD/cpx-linux-amd64"
"$cpx" new hello
cd hello
"$cpx" run
```

首次运行时，`run` 会解析依赖、生成 `cpx.lock`、构建并启动程序。模板在三个原生平台各有一个程序目标和一个测试目标，锁文件共记录六个解。将源码、`cpx.toml` 和 `cpx.lock` 复制到另一受支持平台后，可用当地的 `cpx run --frozen` 重放有效的锁。

cpx 可用 `--frozen` 重放格式 1 的锁文件，保留文件的原始字节。要主动升级到格式 2，运行 `cpx build --lock-only`。仍需使用 0.5.0 或旧版 cpx 时，请保留对应工程的格式 1 锁文件。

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
| 选择目标和配置 | `cpx build 包名/目标名 --release`。默认配置为 `debug` |
| 选择锁文件中的特性组合 | `cpx build --frozen --features threading --condition mode=fast`。可重复指定不同的 `--condition`，用 `--no-default-features` 关闭默认特性 |
| 添加工作区成员的本地依赖 | `cpx add util -p app --path ../util --public --features small`。本地路径相对于所选成员 |
| 批量移除直接依赖 | `cpx remove fmt zstd -p app`。同一事务更新成员清单和工作区锁文件 |
| 查看依赖关系 | `cpx tree` 按根目标展开依赖。用 `cpx tree fmt` 查看 fmt 的引入路径、版本约束和特性 |
| 限制并行编译 | `cpx build -j 4` 或 `cpx build --jobs 4`。不指定时按可用逻辑 CPU 数调度 |
| 查看或关闭进度 | 默认在标准错误流显示实际执行的动作和缓存命中数。`-v` 列出命中动作，`-q` 关闭构建进度。程序和测试仍能输出到终端 |
| 运行测试组 | `cpx test` 逐个运行选中的测试，汇总通过数、失败数和耗时。`cpx test --fail-fast` 在首次失败后结束 |
| 传递程序参数 | `cpx run 目标名 -- 参数`。程序的输入、输出和退出状态传给当前终端 |
| 交付应用 | `cpx build --bundle`。复制整个 `.cpx/dist/<三元组>/<目标名>/`，其中含入口、运行依赖、许可和 `bundle.json` |
| 导出库及安装清单 | `cpx build --frozen --export ../sdk`。可在 `build` 后写根目标名 |
| 接入编辑器 | `cpx build --compile-commands` 生成 `.cpx/ide/compile_commands.json`。向 clangd 指定 `--compile-commands-dir=.cpx/ide`。使用 Zig 的目标会导出标准 Clang 命令以及内置头文件的绝对路径 |
| 检查重编译原因 | `cpx build 包名 --explain` |
| 清理工程生成文件 | `cpx clean` 清理当前工程的构建视图、临时工作目录和 IDE 输出。分发目录和共享缓存可继续使用 |
| 查看可回收缓存 | `cpx clean --cache --dry-run --max-age 30d`。核对结果后运行 `cpx clean --cache --max-age 30d` |
| 清空专用缓存 | `cpx clean --purge-cache --cache-dir ./cpx-cache --dry-run` 预演。去掉 `--dry-run` 后清除该缓存中的工具链、源码、注册表和构建动作。用 `--cache-dir` 定位专用缓存 |
| 完整复核工具链 | `cpx build --compile-commands --verify-toolchain`。按内嵌载荷检查工具、头文件、库以及额外或缺失的文件 |
| 查看版本与管理器的第三方许可 | `cpx --version`（或 `cpx -V`）和 `cpx --licenses` |
| 在脚本中判断失败原因 | `cpx build --frozen --diagnostic-format=json` 将错误码、命令和原因写入标准错误流。也可将该选项放在命令前。子进程失败时附带退出状态 |

`add` 和 `remove` 都可以一次处理多个直接依赖。整批求解成功后才提交成员清单与根锁文件，任一项失败时保留原文件。`add` 的 `--public`、`--optional` 和 `--features` 作用于本批全部依赖。`--path` 每次只添加一个依赖。

`build`、`test` 和 `run` 可用一个位置参数选择目标，并可用 `--release` 选择发布配置。该选项等价于 `--profile release`。显式使用 `--profile` 时省略 `--release`。

cpx 从本地材料解析和构建。`--frozen` 要求现有锁文件与本次请求匹配，并按原样保留锁文件。单独生成锁文件可运行 `cpx build --lock-only`，加上 `--frozen` 可校验完整矩阵。只需准备和构建依赖时，运行 `cpx build --deps-only`。`run` 和 `test` 启动的项目程序继承操作系统的网络权限。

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
| `--offline`、`new --bin`、`add/remove --profile 配置` | 删除这些选项。cpx 默认离线，`new` 默认创建应用工程。添加和移除依赖按整个矩阵求解 |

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

同包库用 `dependencies = ["core"]` 作为私有链接，或在数组内写 `{name = "core", public = true}` 继续传递该库的公开头目录和宏。`.S` 由预处理汇编器处理，`.s` 按普通汇编处理。对于汇编器自己的包含指令，cpx 每次重新汇编，再按实际对象内容复用下游归档和链接动作。

### 在工作区修补第三方源码

把 unified diff 保存到工作区中，例如 `patches/fix.patch`。计算该文件的 SHA-256，把下面的占位符换成实际的 64 位十六进制摘要。表写在工作区根清单内，键名使用注册表名和包名。

```toml
[patches]
"curated/zlib" = [{ path = "patches/fix.patch", sha256 = "<补丁文件的 SHA-256>" }]
```

运行 `cpx tree zlib` 查看生效顺序和源码树摘要。cpx 先应用配方的补丁，再按数组顺序应用工作区补丁。补丁中的路径相对于解包后的源码根，每个 hunk 的行号和上下文都必须匹配。迁移工程时一并复制根清单引用的补丁文件。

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

### 声明纯 C 动态库接口

配方可在 `[port]` 设置 `abi = "c"`，并在 `sharedlib` 目标中声明 `[targets.c-abi]`。下面的例子假设 `include` 已列入该目标的 `public-headers`，且库只公开创建和释放句柄的两个 C 函数。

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

常规 CI 在三个平台运行 `go mod verify`、`go vet ./...` 和 `go build ./cmd/cpx`。随后用生成的管理器创建工程、离线求解、重放锁文件并显示依赖树。发行 CI 使用打包后的 Linux 文件，在隔离环境中验证批量添加依赖、原生构建和库导出。已有本地 Go 测试可用 `go test -race -count=1 ./...` 运行，竞态检测需要支持 cgo 的编译器。构建 C++ 工程时使用打包脚本嵌入工具链后的发行文件。
