# 项目环境与外部 CMake

[cpx 首页](../README.md) · [命令速查](commands.md) · [故障排查](commands.md#troubleshooting)

用 `cpx build`、`cpx run` 和 `cpx test` 时，直接选择清单里的环境即可。要让 CMake、Make、IDE 或其他宿主工具使用同一套编译器和依赖，再用 `cpx venv` 把它们安装到工程内。

[虚拟环境](#venv) · [命名环境和选择规则](#selection) · [接入外部 CMake](#external-cmake) · [刷新与清理环境](#maintenance) · [工作区元数据](#metadata)

<a id="venv"></a>

## 虚拟环境

下面从空目录开始，用 `--portable` 生成带 `ci` 的清单。这里只使用本机目标，无需安装 WASI SDK 或 CMake。如果已经完成 [Wasm 入门](wasm.md#quick-start)，直接进入 `guide` 目录。

```sh
cpx init guide --portable
cd guide
cpx add cpx/fmt --offline
```

将 `src/main.cpp` 换成 [fmt 示例](dependencies.md#add-fmt)的代码，再创建 `ci` 环境并核对工具和库。

```sh
cpx venv --name ci --frozen
cpx env info --env-name ci --json
cpx env check --env-name ci --offline
cpx exec --env-name ci -- pkg-config --modversion fmt
cpx exec --env-name ci -- cpx-c++ -std=c++20 src/main.cpp -o local.exe
cpx metadata --format-version 2 --env-name ci --frozen
```

`pkg-config` 输出 fmt 的版本。`cpx-c++` 将可执行文件写到当前目录。在 PowerShell 运行 `.\local.exe` 或在 Linux 运行 `./local.exe` 可以看到 `answer=42`。Linux 也可把 `-o local.exe` 换成 `-o local`。`cpx exec` 在宿主上运行工具，只为这次调用设置环境变量。

<a id="selection"></a>

## 命名环境和选择规则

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

<a id="external-cmake"></a>

## 接入外部 CMake

如果工程只包含常用的目标、源文件和链接声明，可以先试[直接构建 CMake 工程](toolchains.md#native-cmake)。如果项目用到了 `find_package()`，请安装 CMake 和 Ninja，将两者加入 `PATH`，再按以下步骤使用项目环境。只在可信的工程中执行外部构建脚本。

在[已添加 fmt 的 hello 工程](dependencies.md#add-fmt)根目录创建 `CMakeLists.txt`。已有 CMake 工程可以沿用自己的文件，参考示例中的 `find_package` 和 `target_link_libraries`。

```cmake
cmake_minimum_required(VERSION 3.20)
project(hello LANGUAGES CXX)

find_package(fmt CONFIG REQUIRED)
add_executable(hello src/main.cpp)
target_compile_features(hello PRIVATE cxx_std_20)
target_link_libraries(hello PRIVATE fmt::fmt)
```

```sh
cpx venv --frozen
cpx exec -- cmake -S . -B build -G Ninja
cpx exec -- cmake --build build
```

在 Windows PowerShell 运行 `.\build\hello.exe`，在 Linux 运行 `./build/hello`。程序应输出 `answer=42`。外部 CMake 会把环境 `bin/` 中的编译器路径写入缓存。不同环境应使用不同的构建目录。用 `cpx exec` 启动构建可在执行期间锁定环境。Windows 也可选择 MinGW Makefiles。

<a id="maintenance"></a>

## 刷新与清理环境

- `cpx venv` 默认创建 `.cpx/env`，按一个目标平台、构建配置和工作区成员投影依赖。用 `--include-self` 一并导出成员的库，用 `--no-dev` 排除测试依赖。
- 环境会保存创建时的 `--prebuilt` 策略。`env repair` 和自动刷新沿用该策略。用 `sync` 显式指定新的 `--prebuilt` 策略并成功刷新环境后，环境会保存新策略。`sync --frozen` 刷新环境时也禁止联网和改写锁文件。
- 在没有锁文件的工程中，用 `venv --features` 选择未登记的临时组合时，cpx 不创建锁文件。如果随后用 `cpx lock --no-sync-env` 生成锁文件，`cpx env info --json` 会显示 `stale` 为 `true`。运行 `cpx env repair` 可刷新环境。
- `add`、`remove`、改锁的 `lock` 和 `sync` 支持刷新已有工程环境。加 `--no-sync-env` 可跳过。锁变化后，用 `env info --env-name <名称>` 检查其他环境，按需分别修复。
- 要进入子 Shell，运行 `cpx shell`。要激活当前 Shell，在 Bash/Zsh 运行 `source .cpx/env/activate`，在 PowerShell 运行 `. .\.cpx\env\activate.ps1`，完成后运行 `deactivate`。
- 在工程外运行 `cpx venv ./lab` 可创建独立环境。激活后在工程外使用 `add`、`remove` 和 `lock` 管理它。临时依赖可用 `cpx exec --with cpx/fmt -- pkg-config --modversion fmt`，并按需指定 `--registry-dir`。临时环境按预编译策略分别缓存。加 `--locked` 或 `--frozen` 时，需要已有匹配的缓存环境。
- `cpx clean --env` 清理工程环境。默认的 `cpx clean` 保留环境。头文件同名且内容不同时，用 `--layout isolated` 保留各库独立的路径。

默认的 `strict` 隔离清除宿主的头文件和库搜索变量。外部构建按环境的编译器、库和元数据工作。`cpx build`、`run` 和 `test` 继续使用 cpx 自己的工具调用和沙箱。

<a id="metadata"></a>

## 工作区元数据

```sh
cpx metadata --format-version 1 --locked --offline --profile release
```

格式 1 的 `schema_version` 固定为 `1`。`workspace` 列出根目录及声明的成员。`graphs` 分开记录各根目标的主机、目标、配置、依赖和已启用特性。`packages` 含公开与私有头目录、宏、配对声明，以及预编译状态。

`cpx metadata --format-version 2 --env-name ci --frozen` 另列 `environment`。若清单声明了命名环境，`workspace.environments` 按名称排序列出它们。`state` 区分 `absent`、`materialized`、`different-selection` 和 `stale`。记录包含环境选择及其来源，已有环境还会给出代次和工具链身份。匹配时可以读取组件索引、构建标识和包收据路径。可执行目标的 `runtime` 说明运行器、ABI、申请的权限及已有描述文件路径。实际授权由启动时决定。
