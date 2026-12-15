# 用 cpx/gen 生成版本号头文件

[全部示例](../../README.md#libraries) · [工程清单](cpx.toml) · [源代码](src/main.cpp)

[生成器](src/main.cpp)读取 `data/version.txt`，写出包含 `APP_VERSION` 的 `generated/version.h`。同一个 Wasm 生成器可供 Windows 和 Linux 上的构建使用。

## 构建生成器

示例曾用 cpx 3.0.0-dev.5 验证。在本目录执行构建命令前，先准备[本机的 WASI SDK 35](../../docs/wasm.md#quick-start)。

```sh
cpx build --target wasm32-wasip1 --release --bundle --sbom --frozen
```

将 `.cpx/dist/wasm32-wasip1/release/version/version.wasm` 复制到使用方工程的 `tools/version.wasm`。消费工程只需本机管理器即可执行生成动作。运行器负责挂载声明的文件，直接运行该模块无法提供构建输入。

## 在应用中使用

在使用方工程中创建 `data/version.txt`，写入一行 `1.2.3`。在应用的 `[[targets]]` 下添加以下生成动作。

```toml
[[targets.generate]]
name = "wasi-version"
kind = "wasi"
module = "tools/version.wasm"
inputs = ["data/version.txt"]
outputs = ["generated/version.h"]
args = ["${input:data/version.txt}", "${output:generated/version.h}"]
```

应用代码可以直接包含生成的头文件。

```cpp
#include "generated/version.h"
#include <cstdio>

int main() {
    std::puts(APP_VERSION);
}
```

首次执行 `cpx lock --offline` 后运行 `cpx run --frozen`，应输出 `1.2.3`。修改版本文件再运行，生成器会更新头文件。输入最多 128 字节，含末尾换行。去除末尾换行后，版本须为非空字符串，只允许英文字母、数字、点、加号和连字符。无效输入会中止本次构建。

## 路径和权限

`gen.input` 和 `gen.output` 使用声明中的相对路径。传入生成器的参数分别指向 `/in/data/version.txt` 和 `/out/generated/version.h`。未提供对应参数时，库不会尝试打开同名宿主文件。声明、实际文件访问和最终输出仍由 cpx 检查。

`cpx/gen` 也能用于工作区中的原生生成器。原生工具以隔离的输出目录为工作目录，输入来自相邻的只读目录，需要显式传入 `--allow-native-tools`。WASI 生成动作使用单线程 Preview 1 模块。详见[生成动作说明](../../docs/build.md#generators)。
