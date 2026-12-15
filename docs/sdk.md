# 分发应用与使用 SDK

[cpx 首页](../README.md) · [命令速查](commands.md) · [故障排查](commands.md#troubleshooting)

用户只需运行程序时，交付整个分发目录。其他项目需要链接你的库时，交付安装前缀。对方要从源码离线构建时，另行准备[依赖镜像](dependencies.md#offline-mirror)、源码和工具链。

[分发应用](#bundle) · [导出库](#export) · [导出名](#export-names) · [从 CMake 采集](#from-cmake) · [来源对照](#binary-dependencies) · [私有 SDK](#private-sdk) · [预编译策略](#prebuilt-policy) · [发布二进制库](#publish-prebuilt) · [源码归档](#source-archive)

<a id="bundle"></a>

## 分发可执行程序

在已经生成锁文件的 [hello 工程](../README.md#quick-start)中运行以下命令。

```sh
cpx build hello --release --bundle --sbom --frozen
```

分发目录为 `.cpx/dist/<目标三元组>/release/hello/`。复制整个目录，保留清单、所需的非系统运行库、许可文件和资源。接收端应与目标平台匹配。交付 [Wasm 模块](wasm.md#distribution)时，一起保留 `.wasm.json`。

运行 `cpx export -o ../sdk --sbom` 后，软件物料清单位于前缀的 `share/cpx/sbom.spdx.json`。`cpx build --bundle --sbom` 将清单写到应用分发目录根。清单采用 SPDX 2.3 JSON，可核对构建用到的包、工具链、补丁和许可文件。没有可靠许可证表达式的项标记为 `NOASSERTION`。[SPDX 2.3 规范](https://spdx.github.io/spdx-spec/v2.3/)

<a id="export"></a>

## 导出库与安装清单

在含有库目标或库依赖的工程中运行以下命令。可在 `export` 后写 `包名/目标名` 选择根目标。选择应用时，cpx 导出该应用依赖的库。

```sh
cpx export -o ../sdk --locked
```

用 `-o` 或 `--output` 指定输出目录。命令在标准输出打印安装前缀 `<输出目录>/<内容摘要>` 的绝对路径。每个前缀包含所选库的公开头文件、链接和运行文件、许可，以及 cpx 的 `share/cpx/install.json`。

安装清单记录目标三元组、构建配置、工具链和各库的接口。文件路径相对于安装前缀，复制命令打印的整个目录即可搬移。内容变化会生成新前缀。[在另一个工程使用安装前缀](#private-sdk)

通过头文件提供接口的库可以用 CMake 桥接配置导入。假设包和目标名均为 `plainmath`，在库工程执行 `cpx export plainmath -o ../sdk --cmake`，然后把打印的完整前缀传给消费工程的 `-DCMAKE_PREFIX_PATH`。使用与 SDK 目标和 ABI 相容的编译器，并在消费方的 `CMakeLists.txt` 中链接所需组件。

```cmake
find_package(cpx CONFIG REQUIRED)
target_link_libraries(my_app PRIVATE cpx::plainmath::plainmath)
```

导入名称为 `cpx::<包名>::<目标名>`。消费方使用 CMake 3.24 或更新版本读取 `lib/cmake/cpx/cpxConfig.cmake`。cpx 原生构建和导出由自身完成。共享库的运行文件随 SDK 交付。Windows 启动程序时可将前缀的 `bin` 目录加入 `PATH`。

`cpx export` 还导出格式 1 的 `share/cpx/build-receipt.json`。收据以 `install_sha256` 绑定安装清单，记录动作的参数、设置、逻辑路径，以及生成头文件的摘要和探针结果。用 `cpx explain 包名` 查询缓存命中情况和重编译原因。

历史版本导出的本地 SDK 可能只有 `.cpx-install.json` 和 `share/cpx/install.json`。cpx 会逐项校验文件，再检查安装清单中已有的目标、工具链和编译配置。只有满足消费方 ABI 要求的组件才能参与链接。注册表分发的预编译归档需要构建收据。

<a id="export-names"></a>

## 声明 SDK 导出名

`cpx venv` 和 `cpx export --cmake` 从同一份安装清单生成 CMake 和 pkg-config 文件。可在项目或 port 的库目标上声明上游惯用名。

```toml
[targets.export]
cmake-package = "ZLIB"
cmake-targets = ["ZLIB::ZLIB"]
cmake-legacy-vars = "ZLIB"
pkg-config = ["zlib"]
```

`cmake-legacy-vars` 是旧式 `*_FOUND`、`*_LIBRARIES` 和 `*_INCLUDE_DIRS` 的前缀。`cmake-targets` 可用 `{linkage}` 插入 `static` 或 `shared`。没有声明时，通用 CMake 名为 `包名::目标名`。

<a id="from-cmake"></a>

## 从上游 CMake 安装采集 SDK

作者在上游工程根目录准备 `cpx.toml`，声明包名、版本、依赖和一个库目标。目标的 `cmake-package` 与首个 `cmake-targets` 必须对应上游实际安装的 CMake 包与目标。

```sh
cpx export spdlog --from-cmake -o ../sdk --offline \
  -DSPDLOG_FMT_EXTERNAL=ON -DSPDLOG_INSTALL=ON
```

命令需要本机 CMake 和 Ninja 或 Make。它在严格虚拟环境中配置、构建并安装到临时目录，检查 CMake 安装接口、pkg-config 和二进制文件，再发布带构建收据的 SDK。开发版已在 Linux 验证此流程。

采集范围为单个已安装的库目标、其公开头文件和可由环境提供的依赖。库与导入库要符合 cpx 的 SDK 命名和装载约定。

<a id="binary-dependencies"></a>

## 使用预编译库、私有 SDK 和直连源码

| 库或来源 | 工程用法 |
| --- | --- |
| 预编译静态库 | 配方发布对应目标的静态归档。应用照常声明注册表依赖 |
| 预编译共享库 | 配方发布共享库及所需的运行文件。Windows 需要 DLL 和导入库。应用可用 `cpx build --bundle` 随程序分发 |
| 直连源码归档 | 在 `[dependencies]` 或 `[dev-dependencies]` 中写固定 URL 和归档 SHA-256 |
| 私有 SDK | 将另一个 cpx 工程导出的安装前缀作为本地依赖，可按组件选择库 |

<a id="private-sdk"></a>

## 在另一个工程使用私有 SDK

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

<a id="prebuilt-policy"></a>

## 选择签名预编译产物

原生配方可同时声明锁定源码和 `[[artifacts]]`。制包用 [`cpx registry pack`](registry.md#signing) 的 `--source`、`--artifacts-dir` 和 `--sign-key` 选项。产物可按 `target`、`profile`、`linkage` 和 `cxx-runtime` 选择。使用端须独立配置签名公钥。

- `--prebuilt=auto` 优先验证匹配的产物。回退需要现有锁中的源码归档和源码树摘要。
- `--prebuilt=only` 要求所选目标依赖的二进制库提供兼容的预编译产物。仅使用头文件的组件无需提供二进制库。
- `--prebuilt=never` 选择源码，纯预编译库会报错。

ABI 比较包含 C++ 标准、异常、RTTI、STL ABI 宏、运行库和 CRT。警告、调试信息及裁剪等设置可单独修改。可用 `--diagnostic-format=json` 读取不匹配的字段。工作区内的 `cpx info 包名 --offline --json` 和 `cpx explain 包名 --json` 可查看记录的差异与回退决策。

<a id="publish-prebuilt"></a>

## 发布预编译静态库和共享库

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

<a id="source-archive"></a>

## 直连带 cpx 清单的源码归档

当上游归档带有 `cpx.toml` 时，可在现有 `[dependencies]` 表中增加一行。例子假设上游包名为 `tiny-math`，归档包含受支持的库目标。将地址和摘要换成实际值。

```toml
[dependencies]
tiny-math = { url = "https://sources.example.com/tiny-math-1.2.3.zip", sha256 = "<归档的 64 位十六进制 SHA-256>" }
```

`sha256` 固定原始归档字节。`cpx.toml` 可位于归档根目录或唯一的顶层目录，声明的包名须与依赖名相同。上游没有清单时，可在同一依赖项加上 `port = "ports/tiny-math.toml"`。路径相对于声明依赖的清单，配方须声明同名包和相同的 `source.sha256`。也可指向包含 `port.toml` 的配方目录。测试专用的直连依赖可以写在 `[dev-dependencies]`。

将依赖写入清单后运行 `cpx build`，再用 `cpx export --offline-mirror ../source-inputs.zip` 为离线机器准备所需对象。在线补齐锁定的归档可用 `--locked --fetch`。下载沿用注册表的 HTTPS、镜像和凭据规则。离线时可从本地镜像或缓存取得归档。
