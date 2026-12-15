# 制作配方与维护注册表

[cpx 首页](../README.md) · [命令速查](commands.md) · [故障排查](commands.md#troubleshooting)

如果只想在项目中添加库，从[依赖与离线构建](dependencies.md)开始。以下操作供库作者和注册表维护者使用。

[选择制包命令](#choose-command) · [从原生项目制包](#package-project) · [建立本地注册表](#local-registry) · [发布裸文件并合成 STB 实现](#single-headers) · [制作并签名静态注册表](#pack-port)

<a id="choose-command"></a>

## 选择制包命令

| 手头的材料 | 操作 | 输出 |
| --- | --- | --- |
| 有 `cpx.toml` 的库工程 | `cpx package -o ../review` | 供检查的本地注册表目录，含源码包和配方 |
| 通过检查的 cpx 库工程 | `cpx publish --dry-run --registry-dir ../site`，核对后再发布 | 预览只报告结果，正式执行才写入本地稀疏注册表 |
| 已写好 `port.toml` 的配方 | `cpx registry pack ./recipe --source ./source --registry-dir ./site` | 可供本地读取或部署到 HTTPS 的静态注册表 |
| 要维护旧版离线镜像 | `cpx registry publish local --recipe ./recipe --source ./source --registry-dir ./mirror` | 旧格式的本地注册表 |

<a id="package-project"></a>

## 从原生项目制包

在库的 `cpx.toml` 中维护版本和公开编译接口。可在 `[package]` 增加许可证与文件筛选规则。

```toml
[package]
name = "mathkit"
version = "1.0.0"
license = "MIT"
license-file = "legal/terms.txt"
description = "整数运算库"
repository = "https://example.com/mathkit"
include = ["src/**", "include/**", "tests/**", "legal/**"]
exclude = ["src/experiments/**"]
```

制包跳过 `.cpx/`、版本控制目录、`build/`、`dist/`、工程清单和锁文件。工作区依赖会展平。依赖同时声明 `path` 和 `version` 时，本地构建读取路径，发布配方保留版本约束。可加 `registry` 指定发布后的来源。

```sh
cpx package -o ../review --registry-dir ../site
cpx publish --dry-run --registry-dir ../site
```

`--registry-dir` 可提供验证依赖所需的本地目录。`publish` 将该目录用作输出。签名私钥须位于工作区之外。工作区可用 `--package <包名>` 选择库包。

命令先将源码和配方放进临时注册表，再用空缓存建立独立消费工程。校验包括公开头编译、链接和 CMake SDK 导出。测试目标设 `consumer-test = true` 时，还会在独立工程中编译并运行测试源码。测试只能使用发布后的库接口。任何检查失败都会中止输出。

核对预览结果和签名密钥路径后，用下列命令写入本地目录。

```sh
cpx publish --registry-dir ../site --sign-key ../publisher.pem
```

<a id="local-registry"></a>

## 建立本地注册表

假设要发布的头文件在 `source/include/` 下，将配方保存为 `recipe/port.toml`。

```toml
format = 1

[port]
name = "mathkit"
version = "1.0.0"
revision = 1

[build]
driver = "header-only"

[[targets]]
name = "mathkit"
kind = "header-only"
public-headers = ["include"]
```

```sh
cpx registry publish local --recipe ./recipe --source ./source --registry-dir ./mirror
cpx registry verify --registry-dir ./mirror
```

`cpx registry publish` 将配方和源码写入本地注册表目录。`cpx registry verify` 可读取目录或离线 ZIP，用临时空缓存复算当前索引、历史快照及引用材料的摘要。两条命令都可用 `--registry-dir` 指定路径，加 `--json` 输出结构化结果。其他工程可运行 `cpx add local/mathkit --registry-dir <mirror目录>`。

`--source` 也接受上游归档。配方可在 `[source]` 中设 `strip-components = 0`、`1` 或 `2`，去掉路径开头的指定层数。用 `include-files = ["include/**", "LICENSE"]` 匹配去壳后的路径。cpx 校验原归档的全部字节，再从筛选结果计算 `tree-sha256`。发布整个本地目录时用 `strip-components = 0`。

需要覆盖上游文件时，把普通文件放入 `recipe/overlay/`，其中的路径相对于源码树根。需要补丁时，把文件放在 `recipe/patches/`，并在 `[source]` 中按顺序列出 `patches = ["fix.patch"]`。cpx 先合并 overlay，再应用配方补丁，以 `patched-tree-sha256` 固定结果。

发布命令核对已填写的摘要，并在注册表中的配方副本补齐省略的源码树摘要。该命令读取本地输入。配置在线注册表后，构建可在摘要对象缺失时按配方的 `urls` 获取源码。[配方与锁格式](../DESIGN.md#manifests)

<a id="single-headers"></a>

## 发布裸文件并合成 STB 实现

将已取得的上游 `stb_image.h` 放在 `source/stb_image.h`。记录该文件的 SHA-256。把以下配方保存为 `recipe/port.toml`。用 64 个十六进制字符填写文件摘要，版本号按你使用的源码填写。

```toml
format = 1

[port]
name = "stb-image"
version = "2.30.0"
revision = 1

[source]
kind = "files"

[[source.files]]
path = "stb_image.h"
sha256 = "<stb_image.h 的 SHA-256>"

[build]
driver = "native"

[[targets]]
name = "stb-image"
kind = "staticlib"

[targets.public-header-map]
"stb/stb_image.h" = "stb_image.h"

[[targets.synthesize]]
name = "stb_impl"
language = "c"
defines = ["STB_IMAGE_IMPLEMENTATION"]
includes = ["stb/stb_image.h"]
```

沿用上一节的发布和校验命令。`--source` 指向文件集合所在的目录。`files` 配方按声明的相对路径读取文件，逐个校验字节后生成源码树。`public-header-map` 让应用使用 `#include <stb/stb_image.h>`。`synthesize` 生成一个定义实现宏的 C 翻译单元，并将它编入静态库。消费方链接该组件即可。同一依赖图中多条边选择同一组件时，共用同一实现。

<a id="pack-port"></a>

## 制作并签名静态注册表

将 `port.toml` 和补丁放入配方目录。源码可提供本地目录或上游归档。裸文件集合使用包含这些文件的目录。制包默认检查有效源码树根目录中的 `LICENSE`、`LICENCE` 或 `COPYING` 等许可证文件。

若许可证位于其他位置，在 `[port]` 设置 `license-file = "legal/terms.txt"`。制包会核对最终源码树中该文件的摘要，并要求它是非空普通文件。以下命令把已有的 `recipe` 和 `source` 打包到 `site`。

```sh
cpx registry pack ./recipe --source ./source --registry-dir ./site --registry-name demo
```

制包会校验声明的摘要和补丁，并输出配方、源码及有效树的摘要。可加 `--json` 读取结果。`--registry-name` 省略时，已有目录沿用原名，新目录使用 `local`。`--registry-dir` 也可由 `CPX_REGISTRY_DIR` 提供。

打包结果可直接作为本地注册表查询和消费，也可把目录内的文件放到 HTTPS 静态服务。服务以 `config.json` 所在目录作为注册表根。发布后按在线注册表流程查询或添加包。为某个工程准备 ZIP 时，从该工程的现有锁运行 `cpx export --offline-mirror ../inputs.zip`。[在线注册表流程](dependencies.md#online-registry)

<a id="signing"></a>

### 使用 Ed25519 签名

为制包命令加上 `--sign-key`，传入 PKCS#8 PEM 格式的 Ed25519 私钥文件。将私钥放在制包输入和输出目录之外。发布时只复制注册表输出目录。客户端应通过独立可信渠道取得公钥。

```sh
cpx registry pack ./recipe --source ./source --registry-dir ./signed-site --registry-name demo --sign-key ./publisher.pem
```

为预编译配方签名时，使用 `--artifacts-dir` 配合 `--sign-key`。制包会为已验证的构建收据写入独立的签名证明，原归档按已有摘要保存。

在客户端的 `registries.toml` 声明注册表地址和公钥。键名为 `cpx registry pack` 输出的 `signing-key`，即原始 32 字节公钥的 SHA-256 指纹。值为这 32 字节的标准 Base64 编码，可从发布者的 `config.json` 载荷中读取 `trusted-keys`。将示例地址、指纹和公钥替换为实际发布值。

```toml
[registries.demo]
url = "https://packages.example.com/cpx"
require-signature = true

[registries.demo.trusted-keys]
"<公钥的 64 位十六进制 SHA-256>" = "<原始 Ed25519 公钥的 Base64>"
```

开启 `require-signature` 后，客户端要求受信签名通过验证。严格离线重放仍需要适用的信任配置和镜像内的验证材料。[签名协议](../DESIGN.md#registry-signatures)

<a id="revocation"></a>

### 撤回配方和本机禁用

维护者可在本地稀疏源上执行 `cpx registry yank 'sqlite3@3.55.0#1' --registry-dir ./site --json`。已签名目录须追加 `--sign-key <私钥路径>`。预览返回 `plan_sha256`，用相同选项追加 `--apply <摘要>` 生效。需要恢复时加 `--undo` 重新预览并确认。撤回只排除新的选择，旧锁仍能引用历史证明。

需要连已锁定的修订也拒绝时，将 `CPX_REVOCATIONS` 指向可信的本地 TOML 文件，使用绝对路径。以下是示例策略，包名仅用于说明语法。

```toml
format = 1
[revoked]
"company/example@1.0.0#2" = "内部公告 001，升级到修复版"
```

当前客户端核验配方及使用受管环境时会检查该清单。命中后返回完整性错误，维护者需显式更新依赖并重建。已交付的程序、旧版工具及绕过受管入口的进程不受本机策略追溯控制。
