# cpx

cpx 是面向原生 C 和 C++ 工程的离线包管理与构建工具。每个平台各有一个可执行文件，内含编译器、链接器、归档器和目标系统头文件。第一次构建会将工具链解包到当前用户的缓存。创建和构建示例工程只需操作系统、对应文件和用户可写的磁盘空间。

当前软件版本为 **0.3.0**，清单和锁文件沿用格式 1。Windows x64 使用 LLVM-MinGW 和 UCRT，Linux x86_64 与 macOS ARM64 使用 Zig 的 Clang 驱动。各平台的实测环境、部署基线和验收结果见[版本记录](CHANGELOG.md)。

本地发行文件统一放在 `dist/<软件版本>/`。二进制、精选离线套件和校验清单由制作脚本或 CI 生成，Git 跟踪源码、配方和发行配置。早期工作区在 `dist/` 顶层保留的文件属于 0.1.0。[Windows x64](dist/0.3.0/cpx-windows-amd64.exe) · [Linux x86_64](dist/0.3.0/cpx-linux-amd64) · [macOS ARM64](dist/0.3.0/cpx-darwin-arm64) · [精选离线套件](dist/0.3.0/cpx-offline-registry.zip) · [SHA-256](dist/0.3.0/SHA256SUMS)

## 构建第一个工程

Windows 在存放发行文件的目录中打开 PowerShell。下列命令使用同一个单文件，可直接粘贴。

```powershell
$cpx = (Resolve-Path .\cpx-windows-amd64.exe).Path
& $cpx new hello
Set-Location hello
& $cpx build --offline
& $cpx test --locked --offline
& $cpx run --locked --offline
```

最后一条命令输出 `Hello from hello!`。如要创建静态库，可从上级目录执行 `& $cpx new greeter --lib`，进入 `greeter` 后执行 `& $cpx test --offline`。生成的测试会调用库函数。

构建进度默认写入标准错误流。Windows PowerShell 5.1 脚本若将 `$ErrorActionPreference` 设为 `'Stop'` 并用 `2>&1` 合并输出流，进度行可能使脚本停止。可用 `& $cpx build --offline -q` 关闭进度，或用 `2> build.stderr.log` 单独保存错误流，再检查 `$LASTEXITCODE`。

Linux 在存放发行文件的目录执行以下命令。macOS ARM64 候选文件名为 `cpx-darwin-arm64`，其验证状态见版本记录。

```sh
chmod +x ./cpx-linux-amd64
cpx="$PWD/cpx-linux-amd64"
"$cpx" new hello
cd hello
"$cpx" build --offline
"$cpx" test --locked --offline
"$cpx" run --locked --offline
```

首次 `build` 同时生成 `cpx.lock`。模板声明三个原生目标，一个程序目标和一个测试目标会得到六个锁定解。将源码、`cpx.toml` 和 `cpx.lock` 复制到另一受支持平台后，可用当地平台的 `cpx build --locked --offline` 复用同一份锁。`resolve` 也可以单独生成或刷新整个矩阵。

## 使用精选依赖

`cpx-offline-registry.zip` 可直接传给 cpx，程序在用户缓存内校验并展开。也可提供同内容的 `offline-registry` 目录。将 ZIP 放在工程的上级目录，再在工程根目录运行以下命令。示例假设已将对应可执行文件命名为 `cpx` 并可直接调用，PowerShell 也可以沿用上例的 `& $cpx`。

```sh
cpx add "curated/fmt@=12.2.0" --offline --registry-dir ../cpx-offline-registry.zip
cpx add "curated/zstd@=1.5.7" --offline --registry-dir ../cpx-offline-registry.zip
cpx add "curated/nlohmann-json@=3.12.0" --offline --registry-dir ../cpx-offline-registry.zip
cpx add "curated/zlib@=1.4.0" --offline --registry-dir ../cpx-offline-registry.zip
cpx add "curated/cjson@=1.7.19" --offline --registry-dir ../cpx-offline-registry.zip
cpx install --locked --offline --registry-dir ../cpx-offline-registry.zip
cpx build --locked --offline --bundle
cpx why fmt --locked --offline
```

`fmt` 提供 `<fmt/format.h>`，`zstd` 提供 `<zstd.h>`，`nlohmann-json` 提供 `<nlohmann/json.hpp>`。`zlib` 提供 `<zlib.h>`，`cjson` 提供 `<cjson/cJSON.h>`。第一次在新机器构建已有锁定工程时，同时提供包含对应快照、配方和源码的 `--registry-dir`。导入缓存后可直接离线复用。保存旧锁时，也应保存对应版本的离线输入。[配方、许可证与重建方法](ports/README.md)

fmt 和 nlohmann-json 的第 2 次配方修订声明最低标准为 C++11。若工程使用 C++17，可在 `[package]` 声明 `edition = "c++17"`，并在所用配置（如 `[profiles.debug]`）指定 `cxx-standard = "c++17"`。新版精选 ZIP 也含 0.1.0 锁文件需要的原快照和配方。

## 常用操作

| 任务 | 命令或路径 |
| --- | --- |
| 在现有目录创建工程 | `cpx init` 或 `cpx init . --lib`。已存在的清单、锁、源文件和头文件受到保护 |
| 选择目标和配置 | `cpx build --name 包名/目标名 --profile release`。默认配置为 `debug` |
| 选择锁文件中的特性组合 | `cpx build --locked --features threading --condition mode=fast`。可重复指定不同的 `--condition`，用 `--no-default-features` 关闭默认特性 |
| 修改工作区成员的直接依赖 | `cpx add util -p app --path ../util --public --features small`；移除时用 `cpx remove util -p app`。可选依赖使用 `--optional`，本地依赖路径相对于所选成员 |
| 限制并行编译 | `cpx build -j 4` 或 `cpx build --jobs 4`。不指定时按可用逻辑 CPU 数调度 |
| 查看或关闭进度 | 默认在标准错误流显示实际执行的动作和缓存命中数。`-v` 列出命中动作，`-q` 关闭构建进度。程序和测试仍能输出到终端 |
| 运行测试组 | `cpx test` 逐个运行选中的测试，汇总通过数、失败数和耗时。`cpx test --fail-fast` 在首次失败后结束 |
| 传递程序参数 | `cpx run 目标名 -- 参数`。程序的输入、输出和退出状态传给当前终端 |
| 交付应用 | `cpx build --bundle`。复制整个 `.cpx/dist/<三元组>/<目标名>/`，其中含入口、运行依赖、许可和 `bundle.json` |
| 交付库给其他构建系统 | `cpx export --locked --offline --output ../sdk`。可用 `--format cmake,cps,pkgconfig` 选择格式，用 `--name` 选择根目标 |
| 接入编辑器 | `cpx sync` 生成 `.cpx/ide/compile_commands.json`。向 clangd 指定 `--compile-commands-dir=.cpx/ide`。使用 Zig 的目标会导出标准 Clang 命令以及内置头文件的绝对路径 |
| 检查重编译原因 | `cpx abi-explain 包名` |
| 清理工程生成文件 | `cpx clean` 清理当前工程的构建视图、临时工作目录和 IDE 输出。分发目录和共享缓存可继续使用 |
| 查看可回收缓存 | `cpx gc --dry-run --max-age 30d`。核对结果后运行 `cpx gc --max-age 30d` |
| 清空专用缓存 | `cpx gc --purge-cache --cache-dir ./cpx-cache --dry-run` 预演。去掉 `--dry-run` 后清除该缓存中的工具链、源码、注册表和构建动作。活动命令退出后可重试 |
| 完整复核工具链 | `cpx sync --verify-toolchain`。按内嵌载荷检查工具、头文件、库以及额外或缺失的文件 |
| 查看版本与管理器的第三方许可 | `cpx version`、`cpx licenses` |
| 在脚本中判断失败原因 | `cpx build --locked --offline --diagnostic-format=json` 将错误码、命令和原因写入标准错误流。也可将该选项放在命令前。子进程失败时附带退出状态 |

支持 `--project` 显式指定工程目录或清单。`--cache-dir` 可覆盖 `CPX_CACHE_DIR` 和系统默认用户缓存。`--registry-dir` 可覆盖 `CPX_REGISTRY_DIR`。工作区生成文件位于 `.cpx/`。`--locked` 要求当前矩阵存在且锁定输入仍然匹配，`--offline` 从本地材料构建。`run` 和 `test` 启动的项目程序继承操作系统的网络权限。

Windows 上，普通用户可用 PowerShell 5.1 的 `Remove-Item -LiteralPath $cache -Recurse -Force` 删除 0.2.1 新建的闲置缓存，`$cache` 指向专用缓存目录。清理 0.2.0 遗留的受保护源码，或上次删除只完成了一部分时，使用上表的 `gc --purge-cache`。该命令保留缓存根目录，活动命令占用缓存时返回 `WORKSPACE_BUSY` 和退出码 2。

`-t` 选择目标三元组。构建类命令的 `-p` 选择配置，`add` 和 `remove` 的 `-p` 选择包。向应用透传参数时写在 `--` 之后，例如 `cpx run hello -- --quiet`。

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

运行 `cpx resolve --offline` 锁定所有声明行，再运行 `cpx build --locked --offline --features threading --condition mode=fast` 选择第二行。要保留同一组附加特性并关闭默认特性，在矩阵中另声明 `root-features = ["threading"]` 并传入 `--no-default-features`。

同包库用 `dependencies = ["core"]` 作为私有链接，或在数组内写 `{name = "core", public = true}` 继续传递该库的公开头目录和宏。`.S` 由预处理汇编器处理，`.s` 按普通汇编处理。对于汇编器自己的包含指令，cpx 每次重新汇编，再按实际对象内容复用下游归档和链接动作。

### 在工作区修补第三方源码

把 unified diff 保存到工作区中，例如 `patches/fix.patch`。计算该文件的 SHA-256，把下面的占位符换成实际的 64 位十六进制摘要。表写在工作区根清单内，键名使用注册表名和包名。

```toml
[patches]
"curated/zlib" = [{ path = "patches/fix.patch", sha256 = "<补丁文件的 SHA-256>" }]
```

运行 `cpx resolve --offline` 更新锁，再用 `cpx why zlib --locked --offline` 查看生效顺序和源码树摘要。cpx 先应用配方的补丁，再按数组顺序应用工作区补丁。补丁中的路径相对于解包后的源码根，每个 hunk 的行号和上下文都必须匹配。迁移工程时一并复制根清单引用的补丁文件。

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

`kind = "compile"` 接受 `code`，其内容是一段可独立编译的 C 或 C++ 翻译单元。默认语言为 C，可用 `language = "c++"` 切换。探针只编译或链接，结果来自发行文件中的目标工具链。`cpx sync --locked --offline` 也会准备配置头，可以在首次完整构建之前接入编辑器。要让消费方包含这个头，在 `[targets.configure]` 中设 `public = true`。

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

### 把锁定的库交给 CMake 或 pkg-config

从含有库目标或库依赖的工程运行 `cpx export --locked --offline --output ../sdk`。`../sdk` 用于存放导出的各个版本，命令会在标准输出打印本次安装前缀的绝对路径。内容有变化时会得到新前缀，正在使用旧版的消费者可继续从原路径读取。未传 `--output` 时，cpx 将版本保存在 `.cpx/export/<三元组>/<配置>/` 下。默认同时输出三种格式。复制命令实际打印的整个前缀即可搬移，消费者应选择与库兼容的目标 ABI 和运行库。

使用 CMake 的工程可在 `CMakeLists.txt` 中写 `find_package(fmt CONFIG REQUIRED)` 和 `target_link_libraries(app PRIVATE fmt::fmt)`。配置时用 `-DCMAKE_PREFIX_PATH=<实际安装前缀>` 使传递依赖也能找到相同前缀。CMake 4.3 及以上还能读取其中的 `share/cps/fmt/fmt.cps`。使用 pkg-config 时，将 `<实际安装前缀>/lib/pkgconfig` 加入 `PKG_CONFIG_PATH`，按所需链接方式运行 `pkg-config --cflags --libs fmt` 或 `pkg-config --cflags --static --libs fmt`。这两个工具只供消费项目使用。[CMake 包查找](https://cmake.org/cmake/help/v4.3/command/find_package.html) · [pkg-config 指南](https://people.freedesktop.org/~dbn/pkg-config-guide.html)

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

制作脚本使用 `go.mod` 固定版本的纯 Go Zstandard 编码器。工具链原始归档、精选源码和 Go 模块备齐后，可断网重复制作。Windows 上引导得到的 Go 位于 `.bootstrap/go/bin/go.exe`。质量检查依次运行 `go mod verify`、`go vet ./...` 和 `go test -race -count=1 ./...`。开发机运行竞态检测需要支持 cgo 的编译器。直接 `go build ./cmd/cpx` 生成便于开发的管理器，构建 C++ 工程应使用打包脚本嵌入工具链后的文件。
