# cpx 注册表与离线配方

[cpx 首页](../README.md) · [添加第一个依赖](../docs/dependencies.md) · [数据和图像](#data-and-images) · [ZIP、YAML 和 HTTP](#zip-yaml-http) · [算法](#algorithms) · [应用库](#libraries) · [Wasm 限制](#wasm-limits) · [旧版精选包](#curated-packages) · [维护配方](#maintenance)

<a id="packages"></a>

## 默认源 cpx

开发版将 `cpx-registry.zip` 的内容嵌入管理器。`ports/<包名>/` 保存当前配方，`ports/cpx-history/` 提供仍需按锁重放的旧修订。来源、上游版本和配方修订共同确定所选包。用 `cpx search --target wasm32-wasip1` 查询单线程配方，用 `cpx search --target wasm32-wasip1-threads` 查询多线程配方。

下表列出 86 个包的当前修订和常用导出名。点击包名可查看用法、示例或配方。原生目标覆盖 Windows x64 上的 LLVM-MinGW 和 LLVM MSVC ABI，以及 Linux x86_64 上的 GNU ABI。Wasm 栏的“支持”表示该包同时有单线程和多线程配方，共 77 个包。具体可用接口见[使用限制](#wasm-limits)。CMake 和 pkg-config 列供原生项目使用。

| 包 | 版本和修订 | CMake 链接目标 | pkg-config 模块 | Wasm |
| --- | --- | --- | --- | --- |
| [`algo`](ALGORITHMS.md#algo) | 0.1.0 #1 | `cpx_algo::algo` | `cpx-algo` | 支持 |
| [`algorithms`](ALGORITHMS.md) | 0.6.0 #1 | `cpx_algorithms::algorithms` | `cpx-algorithms` | 支持 |
| [`app`](../examples/wordcount/README.md#app-info) | 0.1.0 #1 | `cpx_app::app` | `cpx-app` | 支持 |
| [`args`](DAILY.md#args) | 0.1.0 #2 | `cpx_args::args` | `cpx-args` | 支持 |
| [`asio`](asio/port.toml) | 1.38.2 #2 | `asio::asio` | `asio` | — |
| [`assignment`](ADVANCED.md#assignment) | 0.1.0 #1 | `cpx_assignment::assignment` | `cpx-assignment` | 支持 |
| [`autodiff`](AUTODIFF.md) | 0.1.0 #1 | `cpx_autodiff::autodiff` | `cpx-autodiff` | 支持 |
| [`bits`](ADVANCED.md#bits) | 0.1.0 #1 | `cpx_bits::bits` | `cpx-bits` | 支持 |
| [`cache`](PRACTICAL.md#cache) | 0.1.0 #1 | `cpx_cache::cache` | `cpx-cache` | 支持 |
| [`cjson`](cjson/port.toml) | 1.7.19 #5 | `cJSON::cJSON` | `libcjson` | 支持 |
| [`cli11`](cli11/port.toml) | 2.7.2 #1 | `CLI11::CLI11` | `cli11` | — |
| [`codec`](DAILY.md#codec) | 0.1.0 #1 | `cpx_codec::codec` | `cpx-codec` | 支持 |
| [`collections`](ADVANCED.md#collections) | 0.1.0 #1 | `cpx_collections::collections` | `cpx-collections` | 支持 |
| [`combinatorics`](ADVANCED.md#combinatorics) | 0.1.0 #1 | `cpx_combinatorics::combinatorics` | `cpx-combinatorics` | 支持 |
| [`config`](LIBRARIES.md#configuration) | 0.1.0 #1 | `cpx_config::config` | `cpx-config` | 支持 |
| [`connectivity`](ADVANCED.md#connectivity) | 0.1.0 #1 | `cpx_connectivity::connectivity` | `cpx-connectivity` | 支持 |
| [`constraints`](PRACTICAL.md#constraints) | 0.1.0 #1 | `cpx_constraints::constraints` | `cpx-constraints` | 支持 |
| [`core`](core/include/cpx/result.hpp) | 0.1.0 #1 | `cpx_core::core` | `cpx-core` | 支持 |
| [`cpp-httplib`](#zip-yaml-http) | 0.70.0 #1 | `httplib::httplib` | `cpp-httplib` | — |
| [`csv-parser`](#data-and-images) | 5.9.1 #2 | `csv::csv` | `csv-parser` | 支持 |
| [`date`](DAILY.md#date) | 0.1.0 #1 | `cpx_date::date` | `cpx-date` | 支持 |
| [`decimal`](DAILY.md#decimal) | 0.1.0 #1 | `cpx_decimal::decimal` | `cpx-decimal` | 支持 |
| [`diag`](LIBRARIES.md#diagnostics) | 0.1.0 #1 | `cpx_diag::diag` | `cpx-diag` | 支持 |
| [`diff`](PRACTICAL.md#diff) | 0.1.0 #1 | `cpx_diff::diff` | `cpx-diff` | 支持 |
| [`doctest`](doctest/port.toml) | 2.5.3 #2 | `doctest::doctest` | `doctest` | 支持 |
| [`dp`](ALGORITHMS.md#dp) | 0.1.0 #1 | `cpx_dp::dp` | `cpx-dp` | 支持 |
| [`ds`](ALGORITHMS.md#ds) | 0.1.0 #1 | `cpx_ds::ds` | `cpx-ds` | 支持 |
| [`eigen`](eigen/port.toml) | 5.0.1 #2 | `Eigen3::Eigen` | `eigen3` | 支持 |
| [`embed`](../examples/wordcount/README.md#embedded-files) | 0.1.0 #1 | `cpx_embed::embed` | `cpx-embed` | 支持 |
| [`fault`](FAULT.md) | 0.1.0 #1 | `cpx_fault::fault` | `cpx-fault` | 支持 |
| [`fmt`](../docs/dependencies.md#add-fmt) | 12.2.0 #7 | `fmt::fmt` | `fmt` | 支持 |
| [`forest`](PRACTICAL.md#forest) | 0.1.0 #1 | `cpx_forest::forest` | `cpx-forest` | 支持 |
| [`fs`](../examples/wordcount/README.md#directories) | 0.1.0 #1 | `cpx_fs::fs` | `cpx-fs` | 支持 |
| [`gen`](LIBRARIES.md#diagnostics) | 0.1.0 #1 | `cpx_gen::gen` | `cpx-gen` | 支持 |
| [`geometry`](ALGORITHMS.md#geometry) | 0.1.0 #1 | `cpx_geometry::geometry` | `cpx-geometry` | 支持 |
| [`glob`](DAILY.md#glob) | 0.1.0 #1 | `cpx_glob::glob` | `cpx-glob` | 支持 |
| [`graph`](ALGORITHMS.md#graph) | 0.1.0 #1 | `cpx_graph::graph` | `cpx-graph` | 支持 |
| [`grid`](ADVANCED.md#grid) | 0.1.0 #1 | `cpx_grid::grid` | `cpx-grid` | 支持 |
| [`gtest`](gtest/port.toml) | 1.18.0 #2 | `GTest::gtest` | `gtest` | 支持 |
| [`http`](NETWORK.md#http-client) | 0.1.0 #1 | `cpx_http::http` | `cpx-http` | — |
| [`interval`](ADVANCED.md#interval) | 0.1.0 #1 | `cpx_interval::interval` | `cpx-interval` | 支持 |
| [`ip`](NETWORK.md#parse-ip) | 0.1.0 #1 | `cpx_ip::ip` | `cpx-ip` | 支持 |
| [`libpng`](libpng/port.toml) | 1.6.59 #2 | `PNG::PNG` | `libpng` | 支持 |
| [`libyaml`](#zip-yaml-http) | 0.2.7 #1 | `yaml::yaml` | `yaml-0.1` | 支持 |
| [`lz4`](lz4/port.toml) | 1.11.1 #2 | `LZ4::lz4_static` | `liblz4` | 支持 |
| [`match`](ALGORITHMS.md#match) | 0.1.0 #1 | `cpx_match::match` | `cpx-match` | 支持 |
| [`matrix`](PRACTICAL.md#matrix) | 0.1.0 #1 | `cpx_matrix::matrix` | `cpx-matrix` | 支持 |
| [`mbedtls`](NETWORK.md#tls) | 4.1.2 #1 | `MbedTLS::mbedtls` | `mbedtls` | — |
| [`merge`](PRACTICAL.md#merge) | 0.1.0 #1 | `cpx_merge::merge` | `cpx-merge` | 支持 |
| [`minizip-ng`](#zip-yaml-http) | 4.2.2 #1 | `MINIZIP::minizip-ng` | `minizip-ng` | 支持 |
| [`net`](NETWORK.md#net) | 0.1.0 #1 | `cpx_net::net` | `cpx-net` | — |
| [`nlohmann-json`](nlohmann-json/port.toml) | 3.12.0 #7 | `nlohmann_json::nlohmann_json` | `nlohmann_json` | 支持 |
| [`number`](ALGORITHMS.md#number) | 0.1.0 #1 | `cpx_number::number` | `cpx-number` | 支持 |
| [`optimize`](OPTIMIZE.md) | 0.3.0 #1 | `cpx_optimize::optimize` | `cpx-optimize` | 支持 |
| [`paths`](PRACTICAL.md#paths) | 0.1.0 #1 | `cpx_paths::paths` | `cpx-paths` | 支持 |
| [`project`](LIBRARIES.md#host-scripts) | 0.1.0 #1 | `cpx_project::project` | `cpx-project` | — |
| [`pugixml`](pugixml/port.toml) | 1.16.0 #2 | `pugixml::pugixml` | `pugixml` | 支持 |
| [`qrcodegen`](#data-and-images) | 1.8.0 #1 | `qrcodegen::qrcodegen` | `qrcodegen` | 支持 |
| [`range`](ALGORITHMS.md#range) | 0.1.0 #1 | `cpx_range::range` | `cpx-range` | 支持 |
| [`rangeset`](PRACTICAL.md#rangeset) | 0.1.0 #1 | `cpx_rangeset::rangeset` | `cpx-rangeset` | 支持 |
| [`schedule`](PRACTICAL.md#schedule) | 0.1.0 #1 | `cpx_schedule::schedule` | `cpx-schedule` | 支持 |
| [`sequence`](PRACTICAL.md#sequence) | 0.1.0 #1 | `cpx_sequence::sequence` | `cpx-sequence` | 支持 |
| [`spatial`](ADVANCED.md#spatial) | 0.1.0 #1 | `cpx_spatial::spatial` | `cpx-spatial` | 支持 |
| [`spdlog`](spdlog/port.toml) | 1.17.0 #4 | `spdlog::spdlog` | `spdlog` | 支持 |
| [`sqlite3`](../docs/wasm.md#sqlite-storage) | 3.55.0 #2 | `SQLite::SQLite3` | `sqlite3` | 支持 |
| [`stats`](ALGORITHMS.md#stats) | 0.1.0 #1 | `cpx_stats::stats` | `cpx-stats` | 支持 |
| [`stb-image`](#data-and-images) | 2.34.0 #1 | `StbImage::stb_image` | `stb-image` | 支持 |
| [`store`](LIBRARIES.md#storage) | 0.1.0 #1 | `cpx_store::store` | `cpx-store` | 支持 |
| [`stream`](ADVANCED.md#stream) | 0.1.0 #1 | `cpx_stream::stream` | `cpx-stream` | 支持 |
| [`suffix`](ADVANCED.md#suffix) | 0.1.0 #1 | `cpx_suffix::suffix` | `cpx-suffix` | 支持 |
| [`table`](DAILY.md#table) | 0.1.0 #1 | `cpx_table::table` | `cpx-table` | 支持 |
| [`task`](../examples/wordcount/README.md#tasks) | 0.1.0 #1 | `cpx_task::task` | `cpx-task` | 支持 |
| [`test`](LIBRARIES.md#compare-environments) | 0.1.0 #1 | `cpx_test::test` | `cpx-test` | — |
| [`text`](DAILY.md#text) | 0.1.0 #1 | `cpx_text::text` | `cpx-text` | 支持 |
| [`timeline`](PRACTICAL.md#timeline) | 0.1.0 #1 | `cpx_timeline::timeline` | `cpx-timeline` | 支持 |
| [`tomlplusplus`](tomlplusplus/port.toml) | 3.5.1 #3 | `tomlplusplus::tomlplusplus` | `tomlplusplus` | 支持 |
| [`totals`](PRACTICAL.md#totals) | 0.1.0 #1 | `cpx_totals::totals` | `cpx-totals` | 支持 |
| [`tree`](ALGORITHMS.md#tree) | 0.1.0 #1 | `cpx_tree::tree` | `cpx-tree` | 支持 |
| [`url`](NETWORK.md#build-url) | 0.1.0 #1 | `cpx_url::url` | `cpx-url` | 支持 |
| [`utf8cpp`](utf8cpp/port.toml) | 5.0.1 #2 | `utf8cpp::utf8cpp` | `utf8cpp` | 支持 |
| [`utf8proc`](#data-and-images) | 2.12.0 #1 | `utf8proc::utf8proc` | `libutf8proc` | 支持 |
| [`websocket`](NETWORK.md#websocket-client) | 0.1.0 #1 | `cpx_websocket::websocket` | `cpx-websocket` | — |
| [`window`](PRACTICAL.md#window) | 0.1.0 #1 | `cpx_window::window` | `cpx-window` | 支持 |
| [`xxhash`](../examples/ledger/README.md) | 0.8.4 #2 | `xxHash::xxhash` | `libxxhash` | 支持 |
| [`zlib`](zlib/port.toml) | 1.4.0 #5 | `ZLIB::ZLIB` | `zlib` | 支持 |
| [`zstd`](../examples/ledger/README.md) | 1.5.7 #5 | `zstd::libzstd_static` | `libzstd` | 支持 |

- `spdlog` 使用外部 `fmt`，`libpng` 公开依赖 `zlib`。`lz4` 为内部散列函数加上 `LZ4_` 前缀，可与独立的 `xxhash` 一同链接。
- `asio` 使用独立版。它和 `cli11` 当前仅提供原生配方。`gtest` 只提供库，测试程序自行定义 `main`。`sqlite3` 在原生目标上启用线程安全，所有目标都关闭扩展动态加载。`LICENSE.sqlite3` 摘自上游头文件。
- 旧锁文件继续使用已锁定的配方修订。为已有工程增加 Wasm 目标时，执行 `cpx lock --offline` 并核对修订变化。若需要升级特定依赖，使用 `cpx lock --upgrade-package <包名> --offline`。迁移步骤见[为已有项目添加多线程 Wasm 目标](../docs/wasm.md#multiple-targets)。

<a id="data-and-images"></a>

### 数据和图像处理

在工程目录运行 `cpx add cpx/csv-parser cpx/utf8proc cpx/qrcodegen cpx/stb-image --offline`。也可只选需要的包。四个包都提供静态库。

| 头文件 | 用法 |
| --- | --- |
| [`<csv.hpp>`](csv-parser/upstream.toml) | 需要 C++17 或更高版本。传入文件名或输入流，用 `csv::CSVReader::try_open` 打开。用 `csv::make_csv_writer` 创建写入器，调用 `try_write_row` 写一行 |
| [`<utf8proc.h>`](utf8proc/upstream.toml) | `utf8proc_NFC` 将 UTF-8 文本规范化为 NFC。`utf8proc_NFKC_Casefold` 适合生成忽略大小写的检索键。检查返回指针，用 `free` 释放结果 |
| [`<qrcodegen.h>`](qrcodegen/upstream.toml) | 调用 C 接口 `qrcodegen_encodeText` 或 `qrcodegen_encodeBinary` 生成矩阵。成功后用 `qrcodegen_getSize` 和 `qrcodegen_getModule` 逐格读取。需要 PNG 时可再添加 `cpx/libpng` |
| [`<stb/stb_image.h>`](stb-image/upstream.toml) | 用 `stbi_load_from_memory` 解码内存中的 JPEG、BMP 等图像，用 `stbi_image_free` 释放像素。配方已生成实现，应用不要再次定义 `STB_IMAGE_IMPLEMENTATION` |

下面的 C++17 函数读取 CSV 的第一条数据。文件首行须包含 `text` 列。每次读取后检查错误，空文件和缺列都返回 `false`。

```cpp
#include <csv.hpp>
#include <string>

bool first_text(const char* path, std::string& text) {
    csv::CSVError error;
    auto input = csv::CSVReader::try_open(path, error, csv::CSVFormat{});
    csv::CSVRow row;
    if (!input || !input->try_read_row(row, error)) return false;
    auto field = row.try_field("text", error);
    return !error && field.try_get(text);
}
```

修订 2 移除了低版本 C++ 的备用头文件引用，避免每次构建重新编译 CSV。已锁定修订 1 的工程可用 `cpx lock --upgrade-package csv-parser --offline` 更新。原锁仍能离线使用。

<a id="zip-yaml-http"></a>

### ZIP、YAML 和 HTTP

在工程目录运行 `cpx add cpx/minizip-ng cpx/libyaml --offline`。两个库均提供 C 接口。[外部 CMake 工程](../docs/environments.md#external-cmake)分别使用 `find_package(minizip-ng CONFIG REQUIRED)` 和 `find_package(yaml CONFIG REQUIRED)`，再链接表中的目标。

- [`minizip-ng`](minizip-ng/upstream.toml) 复用 `cpx/zlib`，支持 STORE 和 DEFLATE。未启用加密、其他压缩后端和旧版 minizip 兼容接口。使用读写器时按下方顺序包含头文件。文件归档用 `mz_zip_writer_open_file` 和 `mz_zip_reader_open_file`，内存归档用 `mz_zip_writer_open` 配合内存流写入，用 `mz_zip_reader_open_buffer` 读取。
- [`libyaml`](libyaml/upstream.toml) 使用 `<yaml.h>`。可以用 `yaml_parser_set_input_string` 设置输入，再用 `yaml_parser_load` 读取文档。检查返回值并释放文档和解析器。`cpx/config` 仍只解析 JSON 和 TOML。

```c
#include <minizip-ng/mz.h>
#include <minizip-ng/mz_strm.h>
#include <minizip-ng/mz_strm_mem.h>
#include <minizip-ng/mz_zip.h>
#include <minizip-ng/mz_zip_rw.h>
```

仅面向原生目标的工程可运行 `cpx add cpx/cpp-httplib --offline`。[`cpp-httplib`](cpp-httplib/upstream.toml) 提供 `<httplib.h>`，支持 HTTP/1.1 客户端和服务端。单独使用该配方时不启用 TLS。需要 HTTPS 或 WSS 客户端时，分别安装 [`cpx/http` 或 `cpx/websocket`](NETWORK.md)，两者都自动引入 Mbed TLS。

Linux 和 Windows LLVM-MinGW 已用 C++11 验证。选择 Windows MSVC ABI 时，建议将 `[package]` 下的 `edition` 设为 `"c++14"` 或更高版本。本次验证使用的 MSVC 标准库在 C++11 下无法单独编译 `<utility>`。Windows 上先包含 `<httplib.h>`，再包含 `<windows.h>`。配方设置 `_WIN32_WINNT=0x0A00` 并链接 Winsock。

外部 CMake 工程用 `find_package(httplib CONFIG REQUIRED)`。使用 pkg-config 时运行 `cpx exec -- pkg-config --static --cflags --libs cpp-httplib` 取得系统库参数。在 Windows 上，外部编译器生成的程序可能依赖环境里的 `libc++.dll` 和 `libunwind.dll`。可在同一环境中运行 `cpx exec -- .\build\app.exe`。

<a id="algorithms"></a>

### 算法与数据结构

运行 `cpx add cpx/algorithms --offline` 安装 0.6.0 整包，或单独添加需要的库。所有算法均使用 C++17 头文件，原生与 Wasm 共用相同的实现。`graph` 公开依赖 `ds` 和 `number`，`range` 与 `dp` 复用 `number` 的整数运算。各库均可使用 `core` 中的 `cpx::result`。

[基础算法指南](ALGORITHMS.md)介绍序列、容器、图、动态规划和统计等 10 个库。[扩展算法指南](ADVANCED.md)介绍批量区间更新、后缀索引、近邻检索、任务分配和流式统计等 10 个库。两组算法都可用 [algokit](../examples/algokit/README.md) 试用。

[实用算法指南](PRACTICAL.md)介绍另外 13 个库，包括列表编辑、缓存、区间集合、差异比较、二维查询、排期和动态连通性。[algolab](../examples/algolab/README.md) 提供 8 个命令。

[优化算法指南](OPTIMIZE.md)介绍遗传算法、模拟退火等 16 种方法。[投影梯度法和 Adam](OPTIMIZE.md#gradient) 可自动计算梯度，也接受手写梯度。目标相互冲突时，可用 [NSGA-II](OPTIMIZE.md#pareto) 比较不同方案。[optlab](../examples/optlab/README.md) 提供任务分配、路线搜索、参数拟合、沿线选址和成本收益取舍的命令行示例。

[自动求导指南](AUTODIFF.md)介绍一元导数、固定维数的前向模式和可复用工作区的反向模式。运行 `cpx add cpx/autodiff --offline` 即可单独使用。`optimize 0.3.0` 已公开依赖该库。

已锁定 `algorithms` 0.1.0 至 0.5.0 的工程可原样重建。要通过整包使用自动求导，请将整包约束改为 `^0.6.0`。若还直接依赖 `optimize`，请同步改为 `^0.3.0`，再运行 `cpx lock --offline`。

<a id="libraries"></a>

### cpx 应用库

[网络库](NETWORK.md)提供 IP 和网段解析、URL 编码、TCP、UDP、HTTP、HTTPS、WebSocket 和 WSS。运行[本机便笺示例](../examples/netnote/README.md)可试用原生网络接口。使用 `net` 时，Asio 随依赖安装。直接依赖 Asio 的旧工程可用 `cpx lock --upgrade-package asio --offline` 更新到修订 2，在 LLVM-MinGW 上启用线程支持。

[`fault`](FAULT.md) 用 `outcome<T, E...>` 声明可能返回的错误域。运行 `cpx add cpx/fault --offline` 即可独立使用。需要转换 `result<T>` 或输出 JSON 时，分别添加 `core` 或 `diag`。见[结算示例](../examples/checkout/README.md)。

[日常工具库](DAILY.md)提供 `args`、`text`、`glob`、`date`、`decimal`、`table` 和 `codec`。七个库只需 C++17 头文件和声明的依赖，外部工程也能使用。`text` 通过 `utf8proc` 处理 Unicode，`glob` 和 `table` 复用 `text`。见[按周汇总工时](../examples/worklog/README.md)。

`args` 修订 2 增加 `<cpx/process_args.hpp>`。在 Windows 上，`parse_main` 读取宽字符命令行，配方自动链接 `shell32`。已有修订 1 的工程可执行 `cpx lock --upgrade-package args --offline`，原有 `parse` 接口保持不变。

`app`、`fs`、`task` 和 `embed` 提供 C 与 C++ 头文件。后三个包公开依赖 `core`，其中包含 `cpx::result<T>` 和错误类型。`embed` 还公开依赖 `zstd`，方便按需解压数据。接口、资源大小限制和命令见[单词统计示例](../examples/wordcount/README.md)。

`config` 合并嵌入设置、文件、环境变量与命令行参数。`store` 在 SQLite 中保存键值。`diag` 和 `gen` 都提供 C 和 C++ 头文件，分别用于诊断和生成器。`project` 和 `test` 在宿主上调用 cpx，可用单文件脚本管理带有 Wasm 目标的工程。详见[六个库的接口与示例](LIBRARIES.md)。

在由 cpx 构建的 `bin` 或 `test` 目标中使用 `app`、`embed`、`config` 以及 Wasm 版 `fs` 和 `store`。这些接口需要目标专用的生成头。外部 CMake、pkg-config 和单独调用环境编译器只提供库接口，无法自动取得目标生成头。

<a id="wasm-limits"></a>

### Wasm 库的使用限制

两个 Wasm 目标分别编译静态库。请在项目的 `portable` 或其他命名环境下构建，也可通过 `cpx exec --env-name <名称> -- cpx-c++ …` 使用环境提供的编译参数和库。两种目标均关闭 C++ 异常和 RTTI。

| 包 | 可用功能和限制 |
| --- | --- |
| `algorithms` 及其 35 个子库 | 使用当前实例的内存。两种目标均可运行，线程目标不会自动并行计算。处理大输入前请核对[基础库上限](ALGORITHMS.md)、[扩展库的内存开销](ADVANCED.md)、[实用库的工作量上限](PRACTICAL.md)、[优化算法的预算与内存限制](OPTIMIZE.md#controls)和[自动求导的节点上限](AUTODIFF.md#workspace) |
| `fault` | 支持类型化错误、传播位置、恢复与 C 状态转换。没有原生异常捕获和原生调用栈接口 |
| `ip`、`url` | 只处理地址、网段、查询参数和表单。没有名称解析和套接字接口 |
| `sqlite3` | 支持内存库和磁盘事务。单线程目标使用 `SQLITE_THREADSAFE=0`，线程目标使用 `SQLITE_THREADSAFE=1`。临时表存入内存，关闭 WAL 和扩展加载 |
| `zlib`、`zstd`、`lz4`、`xxhash` | 支持压缩、解压和散列。Zstd 仅在线程目标启用 `ZSTD_MULTITHREAD`，可设置 `ZSTD_c_nbWorkers`。工作线程计入运行器总额度 |
| `libpng` | 通过底层 `png_read_*` 和 `png_write_*` 接口读写 PNG。未启用 `setjmp` 和简化的 `png_image_*` 接口。致命错误可能终止模块 |
| `utf8cpp` | 支持 UTF-8、UTF-16 和 UTF-32 转换。无异常时，受检转换遇到非法输入会终止模块。先调用 `utf8::is_valid` 检查 UTF-8，或用 `utf8::replace_invalid` 替换无效序列 |
| `args`、`text`、`glob`、`date`、`decimal`、`table`、`codec` | 这些接口只处理传入的数据。读取文件请单独声明目录权限。`table` 在内存中保存整张表，大文件可用 `csv-parser` 分批读取 |
| `csv-parser` | 两种 Wasm 目标都使用流式读取，关闭内存映射、后台线程和 SIMD。使用上面的 `try_*` 接口。读取宿主文件须声明并授予目录权限 |
| `utf8proc`、`qrcodegen`、`stb-image` | 内存操作无需目录授权。用 `stbi_load` 读文件时需要目录读权限 |
| `libyaml`、`minizip-ng` | 支持在内存中读写 YAML 和 ZIP。读 ZIP 文件需要目录读权限。创建后再打开同一个 ZIP，可为输出目录授予 `manage` 权限。WASI 没有默认临时目录，`mz_os_get_temp_path` 返回 `MZ_SUPPORT_ERROR`。该配方在 WASI 上不支持创建或读取符号链接 |
| `spdlog`、`fmt` | 支持控制台输出和授权目录内的日志文件。异步日志需要线程目标。`fmt` 不编译 `os.cc`，关闭 `FMT_USE_FCNTL` 和 `FMT_USE_EXCEPTIONS` |
| `doctest`、`gtest` | 支持常规断言和测试运行。doctest 关闭异常和 POSIX 信号处理，请在主线程执行断言。GoogleTest 关闭异常、POSIX 正则和标准流重定向，未提供死亡测试。仅在线程目标启用 pthread |
| `cjson`、`nlohmann-json`、`pugixml`、`tomlplusplus`、`eigen` | 提供 JSON、XML、TOML 处理和矩阵运算。按无异常模式检查解析返回值和错误状态 |

写入 SQLite 数据库时，把文件放到单独的 `manage` 目录。WASI 默认使用 `unix-dotfile`，需要创建并清理锁目录及回滚日志。两个进程争用写事务时应处理 `SQLITE_BUSY`。请勿让采用不同锁机制的原生客户端同时修改该文件。参见 [SQLite VFS 说明](https://www.sqlite.org/vfs.html)。

只读挂载适合独立快照。先关闭所有写入连接并复制稳定的数据库，再用 `sqlite3_open_v2`、`SQLITE_OPEN_READONLY | SQLITE_OPEN_URI` 和 `file:/input/ledger.db?immutable=1` 打开副本。[SQLite 的不可变模式](https://www.sqlite.org/uri.html)跳过锁和变更检测，文件被并发修改时可能返回错误结果。完整用法见[记账示例](../examples/ledger/README.md)和[目录授权](../docs/wasm.md#permissions)。

### 重建默认源

准备 Python 3.11 或以上版本和当前主机可运行的 cpx。以下命令在仓库根执行，`$CPX` 指向该程序。Windows PowerShell 可把 `python3` 换成 `py -3`。若原始归档已缓存，可省略 `--fetch`。

```sh
python3 scripts/make_registry.py --source cpx --cpx "$CPX" --fetch --output-dir ../site --bundle ../cpx-registry.zip
```

脚本用同一批文件生成静态稀疏站点和离线 ZIP。若目标目录已有不同内容，改用新目录。使用 `--sign-key` 可指定站点外的 Ed25519 私钥。验证时独立配置根公钥，详见[注册表签名](../docs/registry.md#signing)。运行 `scripts/package.py --fetch-registry` 也会制作开发版所需的默认快照。

<a id="curated-packages"></a>

## 兼容源 curated

`ports/curated/` 保存旧版 `cpx-offline-registry.zip` 的六份配方，供已有工程继续重放。切换来源见[迁移历史注册表](../docs/migration.md#registry)。fmt 和 nlohmann-json 使用修订 4，均声明最低 C++11。zstd、zlib 和 cJSON 使用修订 3。这五个包均声明 CMake 和 pkg-config 导出名。

| 包 | 原生构建范围 | 许可证文件 |
| --- | --- | --- |
| `zstd` 1.5.7 | 单线程静态库，包含压缩、解压和字典训练。关闭独立汇编和旧格式解码。公开 `zstd.h`、`zstd_errors.h` 和 `zdict.h`。 | `LICENSE`、`COPYING` |
| `fmt` 12.2.0 | 由 `format.cc` 和 `os.cc` 编译成静态库，包含 C++ 格式化和文件接口。 | `LICENSE` |
| `nlohmann-json` 3.12.0 | 纯头文件库，使用上游发布标签中的合并版 `nlohmann/json.hpp` 和 `nlohmann/json_fwd.hpp`。 | `LICENSE.MIT` |
| `zlib` 1.4.0 | 静态库，包含 DEFLATE 压缩、解压和 gzip 文件接口。公开 `zlib.h` 和 `zconf.h`。上游标签为 `v1.4`。 | `LICENSE` |
| `cjson` 1.7.19 | 由 `cJSON.c` 编译成静态库，公开 `cjson/cJSON.h`。配方补丁接入头文件和链接探针，检测 `locale.h` 和 `localeconv()`。 | `LICENSE` |

spdlog 1.17.0 使用配方修订 2。配方保留上游 CMake 文件，使用外部 fmt 12.2.0，公开 `SPDLOG_FMT_EXTERNAL` 与 `SPDLOG_COMPILED_LIB`。Windows 的 DLL 变体公开 `SPDLOG_SHARED_LIB`。[spdlog 上游版本](https://github.com/gabime/spdlog/releases/tag/v1.17.0)

六份配方声明 Windows x64 和 Linux x86_64 原生目标，三元组列在 `port.toml`。原生驱动编译归档中的源码。cJSON 的探针生成私有 `cjson_config.h`。两个探针都通过时，小数点由 `localeconv()` 取得，否则使用 `.`。

<a id="rebuild-curated"></a>

### 重建兼容源

在项目根目录使用 Python 3.11 或更新版本。Windows PowerShell 可把 `python3` 换成 `py -3`。构建脚本从各包的 `upstream.toml` 读取归档地址、固定摘要、文件清单和许可证位置。

```sh
python3 scripts/make_registry.py --fetch
```

命令将归档缓存到 `.bootstrap/registry-downloads`，在 `dist/<软件版本>/` 中生成镜像目录和 ZIP。版本取自 `internal/version/VERSION`。离线重建时先准备同名上游归档，运行命令时省略 `--fetch`。通过 `--downloads` 可指定另一个缓存目录。构建和安装时，`--registry-dir` 既能接受镜像目录，也能直接读取发行 ZIP。

新版 ZIP 内含 `.cpx-mirror.json`，列出各文件的 SHA-256。热导入会核对原 ZIP 中的清单和磁盘镜像。仍可导入不带文件清单且配方兼容的旧 ZIP，首次使用时须预留临时磁盘空间。管理器将输入 ZIP 限为 2 GiB、单项展开限为 1 GiB、累计展开限为 8 GiB，另检查中央目录、条目数和压缩比。

镜像中的源码对象可用 ZIP、`.tar.gz`、`.tar.xz` 或 `.tar.zst`。原始归档和物化后的源码树各有 SHA-256，格式根据内容识别。解码器内置于发行文件。XZ 输入上限为 128 MiB，其他源码归档最多 2 GiB。XZ 字典和 Zstandard 窗口至多 64 MiB。单个源文件限 1 GiB，整棵物化树限 8 GiB，含头部及填充的 tar 解码流最多 9 GiB。损坏、截断或末尾附加了非法数据的归档会在发布源码树前被拒绝。

0.3.0 交付 ZIP 的外层 Deflate 使用 Python 3.14.4 随附的 zlib-ng 生成。在 Python 3.12.10 和 zlib 1.3.1 下重建，32 个成员各自的 SHA-256 和注册表快照摘要均相同，外层 ZIP 摘要不同。需要逐字节复制作好的 ZIP 时，使用相同的维护端压缩实现。

<a id="maintenance"></a>

## 维护配方

应用库的 `upstream.toml` 使用 `kind = "local"`，逐项列出包内头文件。前五个包沿用 `ports/NOTICE`。后续包用 `notice = "NOTICE.library"` 选择共用说明，两种归档内的文件名均为 `NOTICE`。制包脚本核验归档和源码树摘要。维护者修改头文件后要更新两项摘要。发布新修订时，历史目录应同时保留原配方和对应头文件。

默认源升级时，保留已经发布的配方与源码对象，二者仍须可按旧锁取回。在新修订中核对上游文件清单、线程开关、汇编和生成文件。更新 `upstream.toml` 中的标签、归档摘要和选入文件，再更新 `port.toml` 的版本或修订。生成器在摘要不匹配时报告实际摘要。先核对上游内容与改动，再更新源码树和镜像归档的固定值。

配方补丁放在 `patches/<SHA-256>.patch`，按 `source.patches` 的顺序应用。补丁文件随配方进入镜像并单独核对摘要。`source.tree-sha256` 指补丁前的源码树，`source.patched-tree-sha256` 指应用全部配方补丁后的源码树。

重新生成套件后，使用同一份锁文件在 Windows 和 Linux 上构建。样例用 zlib 和 zstd 分别压缩并解压输入，用 nlohmann-json 和 cJSON 解析同一值，再用 fmt 输出结果。升级 zstd 后还要核对字典训练接口。
