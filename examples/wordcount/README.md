# 用 cpx 应用库统计单词

[全部示例](../../README.md#libraries) · [工程清单](cpx.toml) · [源代码](src/main.cpp)

在包含 `cpx.toml` 的目录执行命令。示例曾用 cpx 3.0.0-dev.4 验证。构建 Wasm 目标前，请按[工具链说明](../../docs/wasm.md#quick-start)准备当前主机的 WASI SDK 35。

## 运行示例

```sh
cpx fetch --all-targets --frozen
cpx run --env-name ci --frozen
cpx run --env-name portable --frozen
cpx run --env-name parallel --frozen --max-threads 1
```

三次运行都应输出 `wordcount 0.1.0 lines=6 words=24`。程序从内置资源读取示例文本，按空白字符分词。第三次运行只给主线程分配名额，程序在主线程上完成所有行的统计。

要改用自己的文件，在当前目录创建 `input` 和 `out`。将 UTF-8 文本保存为 `input/notes.txt`。以下命令将结果写入 `out/report.txt`，再次运行会覆盖上次的结果。

```sh
cpx run --env-name ci --frozen -- notes.txt --save
cpx run --env-name portable --frozen --allow-dir input=./input --allow-write-dir out=./out -- notes.txt --save
```

原生程序使用源码中指定的目录。Wasm 只使用运行器授权的目录。省略文件名时从内置文本读取。省略 `--save` 时只输出到终端。读取指定文件失败时，程序以状态 1 退出。

## 在自己的工程中使用

在项目根目录运行 `cpx add cpx/app cpx/fs cpx/task cpx/embed`。也可单独添加。C++ 接口要求 C++17 或更高版本。C 接口使用同名的 `.h` 头文件。

| 头文件 | 在示例中的用途 |
| --- | --- |
| `<cpx/app.hpp>` | `cpx::app::current()` 读取应用名和版本 |
| `<cpx/embed.hpp>` | `cpx::embed::text("example.txt")` 按需读取内置文本 |
| `<cpx/fs.hpp>` | `cpx::fs::dir("input", "./input")` 指定目录名和原生路径 |
| `<cpx/task.hpp>` | `cpx::task::map(lines, words)` 并行统计，按原顺序返回结果 |

完整声明见 [cpx.toml](cpx.toml)，调用和错误处理见 [main.cpp](src/main.cpp)。库的返回值 `cpx::result<T>` 可直接判断成功与否。成功后用 `*` 或 `->` 读取值。失败时用 `.error().code` 读取错误类别，用 `.error().native` 查看可用的系统错误码。

<a id="app-info"></a>

### 查询应用信息

```cpp
auto app = cpx::app::current();
auto zstd = app.dependency("zstd");
if (zstd) {
    std::printf("zstd revision %u\n", zstd.revision());
}
```

`name()`、`version()`、`target()` 和 `profile()` 分别返回包名、版本、目标三元组和构建配置。`is_wasm()` 判断目标类型。`has_feature("name")` 查询根包启用的特性。依赖查询覆盖实际参与目标构建的直接和传递依赖，返回版本及配方修订。

<a id="embedded-files"></a>

### 嵌入文件

在需要资源的 `[[targets]]` 下添加资源表。该目标须为程序或测试，且能使用 `cpx/embed`。

```toml
[targets.assets]
files = ["assets/**/*"]
compression = "zstd"
```

每个通配模式去掉第一个通配符之前的目录。例如 `assets/images/a.png` 对应 `images/a.png`。单个文件用文件名查找。模式必须匹配文件。不同文件的资源名不能相同，大小写不同也视为重名。

`compression` 默认是 `none`。选择 `zstd` 时，只压缩能缩小的数据。内容相同的文件共用一份数据。用 `entries()` 枚举资源，用 `find(name)` 查询原始大小、存储大小和原始内容的 SHA-256。用 `text(name)` 或 `bytes(name)` 读取数据，找不到时返回 `errc::not_found`。

每个目标最多 4096 个文件。单文件上限为 16 MiB，输入合计上限为 64 MiB。生成的头文件也受 16 MiB 限制，字节数组的文本表示会占用额外空间。Wasm 模块仍须满足运行器限制。

原有 `assets = [...]` 数组用于复制分发文件。同一目标的 `assets` 键只能选择一种写法。

<a id="directories"></a>

### 访问目录

```cpp
auto out = cpx::fs::dir("out", "./out", cpx::fs::access::write);
if (out.available()) {
    auto saved = out.write_text("result.txt", "42\n");
    if (!saved) return 1;
}
```

第二、三个参数只给原生程序指定已有目录和权限，默认权限为只读。原生目录由调用方信任，库会检查相对路径和已有链接。需要隔离不受信任的程序时，使用 Wasm 运行器。Wasm 端根据目录声明和实际挂载判断可用性，缺少挂载时不会改用原生路径。

| 目录权限 | 可调用的接口 |
| --- | --- |
| `read` | `read_text`、`read_bytes` 和 `list`。单次读取默认最多 16 MiB，可传入更小的字节上限 |
| `write` | 增加 `write_text`、`write_bytes` 和 `mkdir` |
| `manage` | 增加 `atomic_write`，在同一目录独占创建临时文件，关闭后重命名替换目标 |

`atomic_write` 不保证断电后数据已写入磁盘。只向程序授权所需目录。权限选项和本机策略见[目录授权说明](../../docs/wasm.md#permissions)。

<a id="tasks"></a>

### 调度任务

```cpp
cpx::task::invoke(compress, calculate_hash);
cpx::task::parallel_for(0, 100, process);
auto job = cpx::task::submit(flush);
job.wait();
```

`parallel_for` 使用左闭右开区间。原生循环复用线程池，调用线程也参与计算。多线程 Wasm 在每轮结束时归还工作线程，单线程 Wasm 顺序执行。循环最多申请 7 个工作线程。

`submit` 无法创建线程时会在当前线程执行。必须使用独立工作线程时，用 `try_submit` 检查结果，失败会返回 `errc::no_worker`，回调不会运行。任务句柄析构前自动等待。启用异常的原生程序可在 `wait()` 时接收任务异常。

每个回调都应能独立完成。避免让某个任务等待另一个尚未启动的任务。并发读写共享数据时由调用方同步。
