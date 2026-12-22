# 依赖、锁文件与离线构建

[cpx 首页](../README.md) · [命令速查](commands.md) · [故障排查](commands.md#troubleshooting)

第一次添加库可直接用完整版的内置快照。给另一台机器准备依赖时，导出离线镜像。只有在使用其他来源时，才需要配置在线注册表或旧版 `curated` 离线包。

[添加 fmt](#add-fmt) · [锁定与离线选项](#lock-options) · [CI 检查](#ci-checks) · [离线 ZIP](#offline-mirror) · [内置库](#bundled-packages) · [在线注册表](#online-registry) · [补丁](#patches) · [旧版依赖](#curated)

<a id="add-fmt"></a>

## 给工程添加 fmt

进入[入门工程](../README.md#quick-start)的 `hello` 目录，先查包，再明确选择 `cpx` 源。

```sh
cpx search fmt --offline
cpx add cpx/fmt --offline
```

`add` 会更新 `cpx.toml` 和 `cpx.lock`。把 `src/main.cpp` 替换为下面的内容。

```cpp
#include <fmt/format.h>
int main() {
    fmt::print("answer={}\n", 6 * 7);
}
```

```sh
cpx run --frozen
cpx tree fmt --frozen
cpx test --frozen
```

程序输出 `answer=42`。依赖树列出引入 fmt 的目标、来源、版本和配方修订。把清单和锁文件一起提交。如果只添加 spdlog，`cpx add spdlog` 会自动引入 fmt。版本范围、条件依赖和升级见[依赖与锁文件](commands.md#dependencies)。

<a id="lock-options"></a>

## 联网选项与锁语义

| 选项 | 是否允许联网 | 如何处理锁文件 |
| --- | --- | --- |
| 不加选项 | 按来源和下载配置决定 | 需要时可更新 |
| `--offline` | 禁止 | 允许生成或更新。适合首次离线构建或编辑依赖 |
| `--locked` | 可按配置补齐锁定的对象 | 要求现有锁与清单匹配，保留锁文件 |
| `--locked --offline` | 禁止 | 检查锁与清单的一致性，保留锁文件 |
| `--frozen` | 禁止 | 直接重放现有锁，跳过刷新检查。仍须有匹配的目标组合和本地材料 |

需要明确按锁联网补件时用 `--locked --fetch`。`--fetch` 与 `--offline`、`--frozen` 互斥。`add` 和 `remove` 会修改锁，支持 `--offline`，不接受 `--locked` 或 `--frozen`。`--frozen` 允许写入构建结果和派生缓存。

<a id="ci-checks"></a>

## 在 CI 中检查依赖

| 操作 | 核验范围 |
| --- | --- |
| `cpx lock --check --offline` | 检查清单与锁的一致性。源码可能尚未备齐 |
| `cpx lock --dry-run --offline --json` | 解析整个工作区，报告待新增、移除或更新的依赖。保留现有锁文件和环境 |
| `cpx fetch --locked` | 按锁取件，核验本机工具链，不编译、不改锁 |
| `cpx fetch --all-targets --locked --json` | 为锁中全部组合准备依赖。`toolchains` 是已核验的本机工具链，`deferred_toolchains` 列出需在其他机器或显式目标下核验的行 |
| `cpx env check --offline` | 核对当前选择的输入、工具链及已有环境，检查可静态判断的构建限制。动态探针仍须实际构建 |
| `cpx build --frozen` | 用现有锁和本地材料构建，允许写入派生缓存和构建结果 |

显式使用 `fetch --env-name <名称>` 可核验本机 MSVC 环境。预取所有目标不安装厂商 SDK。导出注册表镜像时，另行保存编译工具、项目代码、本地依赖和补丁。

`cpx lock --locked` 可按现有锁从已配置的在线注册表为完整矩阵补齐缓存对象。若只想确认依赖真的可用，请在空缓存中[重放离线镜像](#offline-mirror)。

<a id="offline-mirror"></a>

## 导出 ZIP 并在空缓存中重放

在工程根目录导出锁文件中所有目标所需的配方和源码。用 `.zip` 后缀生成 ZIP，用目录名生成目录。需要联网补件时，去掉下例的 `--frozen`。若内置源或本地缓存已包含全部材料，加上 `--frozen` 可断网导出并保持锁文件不变。

```sh
cpx export --offline-mirror ../hello-offline.zip --frozen
```

把工程源码、`cpx.toml`、`cpx.lock`、所用的工作区补丁或本地包，以及 ZIP 复制到离线机器。目标平台须有对应的锁定解，并使用支持这些锁字段的 cpx。假设 ZIP 放在工程上级目录，在离线机器的工程根运行以下命令。`../hello-empty-cache` 应是一个尚未使用的缓存路径。

```sh
cpx build --locked --offline --registry-dir ../hello-offline.zip --cache-dir ../hello-empty-cache
```

`cpx export --offline-mirror` 包含锁中依赖的配方、源码和重放所需的注册表信息。ZIP 内的 `.cpx-mirror.json` 记录每个文件的 SHA-256。交付可执行程序或库时，请改用[应用分发或 SDK 导出](sdk.md)。

历史格式的锁需要其原始索引快照，导出会逐字节保留该快照，并只复制锁选中的版本。`cpx registry verify` 会检查快照中列出的所有版本，适合校验保存了全部历史材料的注册表。

<a id="bundled-packages"></a>

## 选择内置库

默认开发版的 [`cpx` 源](../ports/README.md#packages)含 26 个第三方库和 60 个 cpx 库。86 个包都提供原生配方，其中 77 个同时支持 `wasm32-wasip1` 和 `wasm32-wasip1-threads`。

仅提供原生配方的包有 `asio`、`cli11`、`cpp-httplib`、`http`、`mbedtls`、`net`、`project`、`test` 和 `websocket`。运行 `cpx search --target wasm32-wasip1-threads --limit 100` 查询可用库。同名包的不同修订会一起显示。历史 `curated` 源见[旧版离线 ZIP](#curated)。

运行 `cpx add cpx/algorithms --offline` 后，包含 `<cpx/algorithms.hpp>` 即可使用[算法和数据结构](../ports/ALGORITHMS.md)。只需要图算法时可单独添加 `cpx/graph`。进入 [algokit 示例目录](../examples/algokit/README.md)，执行 `cpx run --frozen -- route A D A:B:3 B:D:4 A:D:9`，可查看从 A 到 D 的最短路线。

`algorithms 0.2.0` 加入[十个扩展库](../ports/ADVANCED.md)。例如，运行 `cpx add cpx/assignment --offline` 即可在工程中使用二分图匹配和最小成本分配。在 `algokit` 目录运行 `cpx run --frozen -- assign "4,1,3" "2,0,5" "3,2,2"`，得到 `cost=5 columns 1 0 2`。

`algorithms 0.3.0` 再加入 [13 个实用库](../ports/PRACTICAL.md)。在 [algolab 示例目录](../examples/algolab/README.md)运行 `cpx run --frozen -- rooms 1:4 2:5 4:7 7:9`，可以看到最少需要两间会议室。

新工程只需要优化算法时，运行 `cpx add cpx/optimize --offline`。在 [optlab 示例目录](../examples/optlab/README.md)运行 `cpx run --frozen -- balance ga 8 7 6 5 4`，遗传算法会把 5 项任务分给两台机器，每台的总耗时都是 15。

只需要导数或梯度时，运行 `cpx add cpx/autodiff --offline`，包含 [`<cpx/autodiff.hpp>`](../ports/AUTODIFF.md)。[`optimize 0.3.0`](../ports/OPTIMIZE.md#gradient) 已公开依赖 `autodiff 0.1.0`。投影梯度法和 Adam 可以直接接收同一个泛型标量函数。

`algorithms` 0.4.0 和 0.5.0 分别固定依赖 `optimize` 0.1.0 和 0.2.0。要使用自动求导，将整包约束改为 `^0.6.0`。如果工程直接依赖 `optimize`，把该条目改为 `^0.3.0`。两项都在清单里时需一起修改，再运行 `cpx lock --offline`。旧锁文件仍可直接用于冻结构建。

在工程目录运行 `cpx add cpx/csv-parser cpx/utf8proc --offline`，即可读取 CSV 并规范化文本。图像解码和二维码生成可分别添加 `cpx/stb-image` 和 `cpx/qrcodegen`。见[头文件、接口和平台限制](../ports/README.md#data-and-images)。

运行 `cpx add cpx/minizip-ng cpx/libyaml --offline` 添加 ZIP 和 YAML 支持。仅面向原生目标的工程还可运行 `cpx add cpx/cpp-httplib --offline` 添加 HTTP/1.1 客户端和服务端。该配方单独使用时不启用 TLS。需要 HTTPS 或 WSS 时，安装 [`cpx/http` 或 `cpx/websocket`](../ports/NETWORK.md)，两者都通过 Mbed TLS 校验证书和主机名。详见 [ZIP、YAML 和 HTTP](../ports/README.md#zip-yaml-http)。

<a id="online-registry"></a>

## 配置注册表并构建

下面用一个独立的工程。先运行 `cpx init demo-client`，再执行 `cd demo-client`。在工程根的 `cpx.toml` 末尾加上以下表。将示例地址替换为你有权使用的注册表地址，注册表名须与服务端 `config.json` 中的 `name` 一致。下面假设服务端注册表名为 `demo`，其中已有 `fmt` 配方。

```toml
[registries.demo]
kind = "sparse"
url = "https://packages.example.com/cpx"
```

可从相同的注册表查询包名、版本、配方修订、特性和支持条件。`cpx registry list` 查询包列表，指定包名时只查询对应包。项目配置写好后，在工程根运行以下命令。

```sh
cpx registry list fmt
cpx add demo/fmt
cpx build
```

`cpx add demo/fmt` 把依赖以简洁行内表写入 `[dependencies]`，更新 `cpx.lock`，并在标准错误流打印解析耗时与 `+ fmt ...` 等依赖变化。可将[前面的 fmt 示例](#add-fmt)写入 `src/main.cpp`，再运行 `cpx run` 检查程序输出。下载进度写到标准错误流，可用 `-q`、`--json` 或 `--diagnostic-format=json` 关闭。

### 选择来源和镜像

`--registry-dir` 优先于 `CPX_REGISTRY_DIR`，两者都指向本地目录或 ZIP。联网配置先加载用户配置目录下的 `cpx/registries.toml`，再用工程根 `cpx.toml` 的 `[registries]` 和 `[mirrors]` 覆盖同名条目。`CPX_REGISTRY_CONFIG` 指定的配置文件优先于工程清单。`CPX_MIRROR` 可用 `源前缀=镜像前缀` 覆盖同一条重写规则。

未限定来源的包优先使用显式单源镜像，其次使用配置的默认源。无其他来源配置时，默认开发版使用内置的 `cpx` 快照。配置正式 HTTPS 地址和根公钥的发行程序会使用指定服务。显式的 `注册表/包名` 限定来源。用户配置根级的 `offline = true` 同时禁止注册表和 WASI SDK 联网取件。

`cpx search <包名片段>` 查询匹配的包。用 `cpx info <[注册表/]包名> --json` 读取版本及摘要。两条命令只读取索引元数据。制包时可在配方的 `[port]` 中填写 `description` 和 `license`。新索引还记录特性、支持条件、预编译 ABI 和收据摘要。旧索引可查询版本和修订。

`cpx registry list --offline` 和 `cpx registry list --frozen` 只查询本地目录或缓存。

### 设置下载策略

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

私有 CA 文件用于补充系统信任根，相对路径以配置文件所在目录为基准。代理默认使用环境设置，`proxy = "direct"` 可直连。Bearer 令牌只发往配置绑定的 HTTPS 来源，同源跳转才保留。镜像可提供首次求解所读的注册表元数据，应配置为你信任的来源。下载的配方与源码仍须通过摘要校验。[协议路径、对象限额和续传](../DESIGN.md#sparse-registry)

<a id="patches"></a>

## 在工作区修补第三方源码

把 unified diff 保存到工作区中，例如 `patches/fix.patch`。计算该文件的 SHA-256，把下面的占位符换成实际的 64 位十六进制摘要。表写在工作区根清单内，键名使用注册表名和包名。

```toml
[patches]
"cpx/zlib" = [{ path = "patches/fix.patch", sha256 = "<补丁文件的 SHA-256>" }]
```

运行 `cpx tree zlib` 查看补丁顺序和源码树摘要。cpx 合并 overlay 并应用配方补丁后，再按数组顺序应用工作区补丁。补丁中的路径相对于源码根，每个 hunk 的行号和上下文都必须匹配。迁移工程时一并复制根清单引用的补丁文件。

<a id="curated"></a>

## 使用旧版精选依赖

`cpx-offline-registry.zip` 可直接传给 cpx，程序在用户缓存内校验并展开。也可提供同内容的 `offline-registry` 目录。为避免与前面添加的 `cpx/fmt` 冲突，请在另一个新建的原生工程中练习。将 ZIP 放在工程的上级目录，在工程根目录运行以下命令。

```sh
cpx add "curated/fmt@=12.2.0" "curated/zstd@=1.5.7" "curated/nlohmann-json@=3.12.0" "curated/zlib@=1.4.0" "curated/cjson@=1.7.19" --registry-dir ../cpx-offline-registry.zip
```

`cpx add` 在同一事务中将这批依赖写入 `cpx.toml` 并更新锁文件。构建时，cpx 按锁取得配方和源码，并将声明的头文件路径、宏和链接输入传给对应目标。要在这个工程中使用 fmt，可将 `src/main.cpp` 改为以下内容。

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

`fmt` 提供 `<fmt/format.h>`，`zstd` 提供 `<zstd.h>`，`nlohmann-json` 提供 `<nlohmann/json.hpp>`。`zlib` 提供 `<zlib.h>`，`cjson` 提供 `<cjson/cJSON.h>`。第一次在新机器构建已有锁定工程时，同时提供包含对应快照、配方和源码的 `--registry-dir`。导入缓存后可直接离线复用。保存旧锁时，也应保存对应版本的离线输入。[配方、许可证与重建方法](../ports/README.md)

fmt 和 nlohmann-json 的最低标准为 C++11。若工程使用 C++17，可在 `[package]` 声明 `edition = "c++17"`，并在所用配置（如 `[profiles.debug]`）指定 `cxx-standard = "c++17"`。新版精选 ZIP 仅含当前修订。需要重放旧版工程时，请保留原版本的 cpx、清单、锁文件和离线套件。
