# C/C++ 工程与构建配置

[cpx 首页](../README.md) · [命令速查](commands.md) · [故障排查](commands.md#troubleshooting)

一个源文件可以直接运行。多文件工程用 `cpx.toml` 描述目标、依赖和构建条件。下面的清单片段各自独立，除非注明使用同一个工程。

[运行单文件脚本](#scripts) · [编译条件与接口](#conditions) · [组件和链接](#components) · [配置头](#config-headers) · [C 动态库](#c-abi) · [生成器](#generators) · [预编译头与汇编](#precompiled-headers) · [C++20 模块](#cpp-modules)

<a id="scripts"></a>

## 运行单文件脚本

单个 C 或 C++ 源文件可以直接运行。用可重复的 `-w` 或 `--with` 传入临时依赖，也可以在源码顶部写入 `// /// cpx` 内联元数据块。

```sh
cpx init --script hello.cpp
cpx add --script hello.cpp "fmt@^12.2.0"
cpx run hello.cpp
cpx run --with nlohmann-json hello.cpp -- --arg1
```

也可以直接把下面的示例保存为 `hello.cpp`，再执行 `cpx run hello.cpp`。内联元数据支持简洁依赖列表和标准 `[dependencies]` 表。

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

脚本的清单、锁和产物位于全局缓存的 `scripts/<sha256(绝对路径)[:16]>/`。程序继承调用目录及标准输入输出。命中所有缓存时，cpx 静默启动程序。清理缓存时如遇到 `CACHE_FAILED`，请查阅[按错误码排查](commands.md#troubleshooting)。

内联元数据还可声明 `defines`、`system-libraries`、`registries`、`mirrors` 和 `profiles`。同名的 `--with` 依赖覆盖本次运行的内联声明。

<a id="conditions"></a>

## 编译条件与接口

下例同时启用 `threading` 和 `mode=fast` 时，C17 应用会得到宏 `APP_THREADS=1`。将文件保存为 `cpx.toml`，再创建至少一个含 `main` 的 `src/*.c` 文件。示例的矩阵使用 Linux 原生目标，Windows 可换成 `x86_64-w64-windows-gnu`。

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

Windows 的 LLVM-MinGW 载荷支持 ASan、UBSan 及二者组合。选择 ASan 时，应用分发目录会包含对应的运行时 DLL。

Linux 的 Zig 载荷支持显式 UBSan、ThinLTO 和完整 LTO，未包含 ASan 运行库。启用 UBSan 时，违规程序可能直接触发 trap。

C ABI 核验需要原生对象。如果目标同时启用 C ABI 契约和 LTO，cpx 会在规划时报告冲突。

同包库用 `dependencies = ["core"]` 作为私有链接，或在数组内写 `{name = "core", public = true}` 继续传递该库的公开头目录和宏。

<a id="components"></a>

## 选择库组件和链接条件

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

<a id="config-headers"></a>

## 从目标工具链生成配置头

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

<a id="c-abi"></a>

## 声明纯 C 动态库接口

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

[WASI 生成器示例](../examples/versiongen/README.md)使用 Preview 1 命令入口。它从只读 `/in` 读取声明的文件，并把声明的输出写到 `/out`。如果模块来自构建依赖，设置 `tool = "codegen"`，并在 `module` 中填写相对于该依赖源码根目录的 `.wasm` 路径。`[build-dependencies]` 按主机求解。用 `[paired-dependencies]` 可关联需要配套版本的主机生成器与目标库。参数中的 `${input:路径}` 和 `${output:路径}` 各自占一个完整参数。

原生工具须由同一工作区的成员提供。比如在应用成员中声明 `[build-dependencies]` 的 `codegen = { path = "../codegen" }`，再在生成动作中写 `kind = "tool"` 和 `tool = "codegen/write_header"`。应用和 `codegen` 都须列在工作区成员中，`write_header` 是 `codegen` 的二进制目标名。

每次运行时显式传 `cpx build --allow-native-tools`，`run`、`test` 和 `sync --ide-only` 也可带此选项。缺少执行许可、工具来源不合规或无法建立执行隔离时，cpx 报告 `OFFLINE_TOOL_UNSUPPORTED`。Linux 的原生生成器需要 Landlock ABI 3 或更新版本。

内置和 WASI 生成动作可命中缓存。原生生成器每次调用都会执行。生成内容一致时，下游仍可复用编译和链接结果。

<a id="precompiled-headers"></a>

## 复用预编译头和汇编对象

在编译源码的 `[[targets]]` 中设 `pch = "include/prefix.hpp"`，路径指向包内的普通头文件。cpx 按语言和有效编译参数准备预编译头，再供该目标的翻译单元使用。命名模块的接口单元和导入者使用头文件的文本包含参数。修改预编译头或它实际读取的头文件后，相关动作会重新执行。

编译数据库分别记录预编译头的生成命令和普通翻译单元的编译命令。翻译单元通过 `-include` 引用源头文件，编辑器可直接读取源码。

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

cpx 先完成生成和扫描，再按导入关系构建二进制模块接口（BMI）。当前 Windows LLVM-MinGW 和 Linux Zig 发行载荷使用编译器预处理，由 cpx 读取预处理输出中的命名模块声明。带经校验 `clang-scan-deps` 的 Clang 载荷可读取 P1689 格式。

导入须有可见的模块提供者，模块重名和循环依赖会在编译前报告。导出的编译数据库为使用方记录实际的模块文件参数。[模块调度](../DESIGN.md#module-scheduling)

也可以用 `cpx export --frozen -o ../sdk` 导出应用依赖的 `mathkit` 库。按[私有 SDK 用法](sdk.md#private-sdk)将应用依赖切换到导出的前缀，再运行 `cpx lock` 和 `cpx run --frozen`。安装前缀随库携带模块接口源文件及其 SHA-256。cpx 校验后为消费方构建 BMI，并链接 SDK 中已有的接口对象。
