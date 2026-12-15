# cpx 应用和宿主库

[配方与平台](README.md#packages) · [Wasm 限制](README.md#wasm-limits) · [应用库和示例](../README.md#libraries)

从 cpx 3.0.0-dev.5 起，可以在原生或 Wasm 应用里使用 `config`、`store`、`diag` 和 `gen`。管理工作区、对比多个环境的任务由宿主脚本中的 `project` 和 `test` 负责。六个包均为 `0.1.0 #1`，C++ 接口要求 C++17。

| 想做的事 | 安装位置 | 头文件 |
| --- | --- | --- |
| [给设置指定默认值并追踪覆盖来源](#configuration) | 应用 | [config.hpp](config/include/cpx/config.hpp) |
| [把一组设置写入同一个事务](#storage) | 应用 | [store.hpp](store/include/cpx/store.hpp) |
| [在终端或日志中输出结构化错误](#diagnostics) | 应用或工具 | [diag.hpp](diag/include/cpx/diag.hpp)、[diag.h](diag/include/cpx/diag.h) |
| [从声明的输入生成源码或头文件](#diagnostics) | 生成器 | [gen.hpp](gen/include/cpx/gen.hpp)、[gen.h](gen/include/cpx/gen.h) |
| [查询项目、检查锁、构建、测试和打包](#host-scripts) | 宿主脚本 | [project.hpp](project/include/cpx/project.hpp) |
| [对比程序在不同环境中的行为](#compare-environments) | 宿主脚本 | [test.hpp](test/include/cpx/test.hpp) |

在已有项目中运行 `cpx add cpx/config cpx/store cpx/diag --offline`，或直接试用[设置管理示例](../examples/settings/README.md)。生成器工程可单独添加 `cpx/gen`。单文件脚本在源码顶部声明依赖，示例见下文。

<a id="configuration"></a>

## 配置与来源

`config` 按键合并设置。下表从高到低排列，先匹配的来源决定最终值。

| 优先级 | 来源 | 怎样提供 |
| --- | --- | --- |
| 1 | 命令行 | `load(argc, argv, options)` 读取 `--set server.port=9000` 或 `--set=server.port=9000`。同一键取最后一次赋值，遇到 `--` 停止 |
| 2 | 环境变量 | 用 `options.environment` 映射键和变量名。Wasm 还需清单声明及 `--allow-env` 授权 |
| 3 | 外部文件 | 同时指定 `options.directory` 和相对文件名 `options.file` |
| 4 | 当前构建配置 | 例如 `release` 配置使用嵌入资源 `config/release.toml` 或 `config/release.json` |
| 5 | 默认值 | 嵌入资源 `config/default.toml` 或 `config/default.json` |

```cpp
#include <cpx/config.hpp>
#include <cstdio>

int main(int argc, char** argv) {
    cpx::config::options opt;
    opt.environment = {{"server.port", "APP_PORT"}};
    auto cfg = cpx::config::load(argc, argv, opt);
    if (!cfg) return 2;
    auto port = cfg.get<int>("server.port", 8080);
    if (!port || *port < 1 || *port > 65535) return 3;
    auto origin = cfg.source("server.port");
    std::printf("port=%d source=%s\n", *port, origin.empty() ? "fallback" : std::string(origin).c_str());
}
```

直接调用 `load()` 只读取自动发现的资源。示例中的 `assets/config/default.toml` 进入资源索引后名为 `config/default.toml`。同一层缺少自动发现的资源时跳过该层，同时存在两种扩展名时报告冲突。可以用 `options.defaults`、`options.profile` 指定确切的资源名。显式指定的资源或文件必须可读，加载失败时用 `cfg.problem()` 定位来源，`cfg.error()` 提供错误码。

支持嵌套对象或 TOML 表，叶子值为字符串、布尔、整数或有限浮点数。键段由英文字母、数字、下划线和连字符组成，查询时用点连接。数组、日期、空值和重复的 JSON 键会使加载失败。环境变量与命令行保留字符串原文，读取布尔和数值时按 JSON 标量解析。

`require<T>(key)` 和 `get<T>(key)` 都返回 [`cpx::result<T>`](core/include/cpx/result.hpp)。`get<T>(key, fallback)` 只在键缺失时采用备用值。文件中把整数写成字符串、数值超出范围、显式文件缺失时，调用方会收到错误。先检查结果，再用 `*result` 或 `result->` 访问值。

<a id="storage"></a>

## SQLite 存储

| 入口 | 原生默认位置 | Wasm 权限 |
| --- | --- | --- |
| `cpx::store::memory()` | 进程内存 | 无需目录 |
| `cpx::store::open("settings")` | 当前目录的 `settings.db` | `store` 槽需要 `manage` |
| `cpx::store::snapshot("settings")` | 当前目录的 `settings.db` | `input` 槽需要 `read` |

第二个参数可以写成 `{"store", "data", 1000}`，依次指定目录槽、原生根目录、SQLite 繁忙等待毫秒数。根目录须已存在，文件名由单个名称加 `.db` 得到。打开失败后检查 `db.error()`，程序不会自动切换到内存库。

```cpp
#include <cpx/store.hpp>
#include <cstdio>

int main() {
    auto db = cpx::store::memory();
    if (!db) return 1;
    auto migrated = db.migrate(1, [](auto& tx, int, int) {
        return tx.batch({{"theme", "dark"}, {"count", 0}, {"enabled", true}});
    });
    if (!migrated) return 2;
    auto count = db.get<int>("count");
    if (!count) return 3;
    auto json = db.export_json();
    return json && std::puts(json->c_str()) >= 0 ? 0 : 4;
}
```

- `set`、`get<T>` 和 `erase` 按键操作。键是非空 UTF-8 文本，不能包含空字符。值支持 UTF-8 字符串、有符号 64 位范围内的整数、有限双精度数和布尔值。布尔值与整数分开读取。
- `transaction(callback)` 传给回调一个数据库引用，回调返回 `cpx::result<void>`。失败时回滚。`batch` 可以嵌入事务，`export_json()` 按键排序输出对象。
- `version()` 读取 SQLite 的 `user_version`。`migrate(target, callback)` 仅在升级时调用回调，向它传入数据库、原版本与目标版本。写入和版本号一起提交。相同版本跳过回调，降级返回错误。
- 请为设置库使用独立的数据库文件。只读快照用 `immutable=1` 打开，必须是已关闭、内容稳定且无待处理日志的副本。不要让原生程序和 Wasm 程序同时写同一个文件。

<a id="diagnostics"></a>

## 诊断与生成器

`diag::error`、`warning` 和 `note` 默认写标准错误流。`emit()` 报告输出是否成功。`exit(n)` 输出后返回整数 `n`，可从 `main` 返回，让局部对象照常析构。

```cpp
return cpx::diag::error("STORE_UNAVAILABLE")
    .message("无法打开数据库")
    .hint("请检查 store 目录的管理权限")
    .json().exit(3);
```

去掉 `.json()` 即可获得文本。JSON 每行一条记录，包含 `level`、`code`、`detail` 和可选的 `hint`。请传入 UTF-8 文本。C 接口可用 `cpx_diag_emit(CPX_DIAG_JSON, CPX_DIAG_ERROR, code, detail, hint)`。

`cpx::gen::context gen(argc, argv)` 将生成动作的参数与文件名对应。`gen.input("data/version.txt", 128)` 最多读取 128 字节，省略上限时默认为 16 MiB。`gen.output("generated/version.h").write(text)` 写入生成目录。C 接口用 `cpx_gen_input` 和 `cpx_gen_output` 取得 `FILE*`，调用方负责关闭并检查错误。完整清单和构建命令见[版本号生成器](../examples/versiongen/README.md)。

<a id="host-scripts"></a>

## 宿主脚本

应用要面向 Wasm 时，将以下脚本与应用清单分开。`cpx run release.cpp --offline` 从当前目录启动脚本。原生程序可通过 `CPX_EXECUTABLE` 找到启动它的管理器。也可用 `open(root, executable, environment)` 明确指定管理器路径和默认环境。独立启动时若两者都未提供，库在 `PATH` 中查找 `cpx`。

```cpp
// /// cpx
// dependencies = ["cpx/project"]
// ///
#include <cpx/project.hpp>
#include <cstdio>

int main() {
    auto project = cpx::project::open(".");
    if (!project) return 1;
    for (const auto& dep : project.dependencies())
        std::printf("%s %s\n", dep.name().c_str(), dep.version().c_str());
    auto preview = project.lock_diff();
    if (!preview) return 2;
    return std::puts(preview.out.c_str()) < 0 ? 3 : 0;
}
```

| 调用 | 结果或行为 |
| --- | --- |
| `members()`、`targets()`、`environments()` | 清单声明的成员、当前选择下的根目标、已声明的命名环境。`refresh()` 重新读取元数据 |
| `dependencies()`、`why("zstd")` | 依赖按包 ID 去重，保留启用的特性。`why` 给出逐级名称路径，详细约束见 `tree("zstd").data` |
| `metadata("ci")`、`diff("ci", "portable")` | 读取格式 2 元数据，或以 JSON Patch 表示两个环境的目标、配置及依赖图差异 |
| `lock_check()`、`lock_diff()` | 检查锁是否匹配，或离线预演解析。`diff()` 等同于 `lock_diff()`。`lock_diff(true)` 预演升级 |
| `env_check("ci")`、`build("ci")`、`bundle("portable")` | 检查本地输入、冻结构建、生成带 SPDX 清单的分发目录。构建和打包可在第二个参数指定目标 |
| `test("ci")`、`test_results()` | 运行清单中的测试目标，读取上一次的逐目标报告。测试失败时仍可读取已生成的报告 |
| `run(name, options)` | 冻结运行程序。`run_options` 包含参数、标准输入、工作目录、线程额度、时限和 WASI 授权 |
| `clean()`、`clean(true)` | 清理项目构建视图，或仅清理分发目录 |

命令结果的 `status` 是管理器的退出状态，`-1` 表示宿主调用或响应处理失败。`out`、`err` 保存输出，单流最多捕获 32 MiB。`data` 保存结构化结果，`diagnostic` 保存管理器错误。`run` 的 `child_exit` 单独表示实际应用退出码。构建失败、启动被拒和程序退出是三种不同结果。

命令行也能使用 `cpx lock --dry-run --offline --json`。它返回 `dry_run` 和依赖变化，有变化时附带 `lock_changed: true`。可加 `--upgrade` 或 `-P 包名`。预演只用于工作区，与 `--check`、`--locked`、`--frozen` 互斥。

<a id="compare-environments"></a>

## 比较运行环境

宿主脚本声明 `dependencies = ["cpx/test"]` 并包含 `<cpx/test.hpp>`。下面的片段在[设置管理示例](../examples/settings/README.md)目录中运行，假定宿主没有设置 `SETTINGS_THEME`。

```cpp
auto suite = cpx::test::suite("settings");
suite.environments({"ci", "portable", "parallel"});
suite.run().expect_exit(0).compare_stdout();
suite.environment("parallel").max_threads(1).expect_exit(0);
suite.reset().environment("portable").allow_dir("unknown", "data").expect_denied();
std::puts(suite.report_text().c_str());
return suite.exit_code();
```

每次运行给每个环境创建独立的临时工作目录。`file("input/local.toml", text)` 写入初始文件。`allow_dir`、`allow_write_dir` 和 `allow_manage_dir` 接受槽名及临时目录下的相对路径，`allow_env` 指定变量名。原生应用直接访问工作目录，仍有宿主进程的权限。Wasm 还要满足清单和运行器策略。

`args`、`stdin_text` 和 `timeout("10s")` 设置程序参数、标准输入和时限。更新选项后，首个断言会在需要时启动新一轮。`reset()` 清空运行选项和初始文件，保留已选环境与历史结果。

`expect_stdout`、`expect_stderr` 和 `expect_file` 精确比较字节，包括换行。`compare_file` 比较同一轮各环境的文件内容，并在报告中附上 XXH64。`expect_denied()` 只接受启动前的 `WASI_PERMISSION_DENIED`。未指定其他退出预期时默认要求程序返回 0。`report_text()` 将报告序列化为 JSON，遇到无效 UTF-8 时使用替换字符。
