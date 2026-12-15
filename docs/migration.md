# 迁移旧项目

[cpx 首页](../README.md) · [命令速查](commands.md) · [故障排查](commands.md#troubleshooting)

先运行 `cpx version --json`，再查看[版本索引](../CHANGELOG.md#versions)。本地早期标签与同名的公开版可能使用不同命令。迁移前保留原版程序、工程清单、锁文件、补丁和离线输入，便于比对和回退。

[从 2.x 迁移到 3.0](#from-2-x) · [迁移历史注册表](#registry) · [从 1.x 迁移到 2.0](#from-1-x) · [从 0.7.0 迁移脚本](#from-0-7)

<a id="from-2-x"></a>

## 从 2.x 迁移到 3.0

1. 备份原清单和锁文件。检查 `workspace.resolve-targets`、默认目标和各处的 `when` 条件，移除不再支持的目标及其专用配置。新模板默认使用 `x86_64-w64-windows-gnu` 和 `x86_64-unknown-linux-gnu`。Windows 的 `x86_64-pc-windows-msvc` 仍可显式选择。
2. 使用本地 SDK 时，先核对工具链和 ABI。Linux 发行工具链摘要已变更，请在库工程运行 `cpx export <库目标> -o ../sdk`，将消费工程的 `prefix` 更新为新路径。使用预编译包时，需要维护者为新工具链重新构建。
3. 无外部依赖的工程运行 `cpx lock --offline`。使用精选库时，请准备 3.0 的离线套件，运行 `cpx lock --offline --upgrade --registry-dir ../cpx-offline-registry.zip`。该命令会在版本约束内重新选择依赖，请检查锁文件差异。
4. 运行 `cpx lock --check --offline` 和 `cpx build --frozen`。如需在空缓存中构建，请同时传入 `--registry-dir`。

cpx 可用 `--locked` 或 `--frozen` 重放格式 1 的锁文件，保留文件的原始字节。要主动升级到格式 2，运行 `cpx lock`。仍需使用 0.5.0 或旧版 cpx 时，请保留对应工程的格式 1 锁文件。

<a id="registry"></a>

## 迁移历史注册表

旧项目使用 `curated` 时，先保存匹配的镜像、清单和锁。要切换到 `cpx`，请在工作区根目录用可读取目标源的配置预览。使用内置快照时，不要把只含 `curated` 的旧 ZIP 指定为本次目标来源。

```sh
cpx registry migrate --from curated --to cpx --offline --json
```

核对涉及的成员、来源、上游版本、配方修订和摘要。需要执行迁移时用相同参数追加 `--apply <预览摘要>`。任一输入变化都会使确认失效。预览允许填充缓存，只有应用时才提交清单与锁。无法保持已锁定的上游版本或无法安全迁移补丁时，命令会停止。迁移后逐个重建已受影响的环境，并执行冻结构建。

<a id="from-1-x"></a>

## 从 1.x 迁移到 2.0

本表适用于早期本地 1.x 脚本。2.0 将 `build`、`tree` 和 `clean` 的部分选项拆成独立命令。[GitHub 公开版 1.0.0](https://github.com/lyts825/cpx/blob/4e56494aea91ce14338a61d66e415193d430b6b2/USAGE.md) 已使用右栏的命令。

| 早期本地 1.x 命令 | 2.0 命令 |
| --- | --- |
| `cpx new [目录]` | `cpx init [目录]`（并新增 `cpx init --script`） |
| `cpx build --lock-only [--upgrade\|--upgrade-pkg pkg]` | `cpx lock [--upgrade\|-P pkg]`（校验锁用 `cpx lock --check`） |
| `cpx build --deps-only`、`cpx build --compile-commands` | `cpx sync`、`cpx sync --ide-only` |
| `cpx build [目标] --export <目录>` | `cpx export [目标] -o <目录>` |
| `cpx build --export-offline <路径>` | `cpx export --offline-mirror <路径>` |
| `cpx build <目标> --explain` | `cpx explain <目标>` |
| `cpx build --pack-port <配方>` | `cpx registry pack <配方>` |
| `cpx tree --registry [包名]` / `--verify` / `--publish` | `cpx registry list [包名]` / `verify` / `publish` |
| `cpx clean --cache`、`cpx clean --purge-cache` | `cpx cache prune`、`cpx cache clean`（查看路径用 `cpx cache dir`） |
| `cpx add --update <pkg>` | 直接运行 `cpx add <pkg>`（默认幂等） |

<a id="from-0-7"></a>

## 从 0.7.0 迁移脚本

旧脚本可直接改用当前命令。需要核对早期本地版 1.0.0 的写法时，运行 `git show 94da9c6:README.md`。

| 0.7.0 脚本 | 当前命令 |
| --- | --- |
| `cpx init [目录]`、`cpx new [目录]` | `cpx init [目录]` |
| `cpx why 包名`、`cpx resolve` | `cpx tree 包名`、`cpx lock` |
| `cpx install`、`cpx sync` | `cpx sync`、`cpx sync --ide-only` |
| `cpx export [目标] --output 目录` | `cpx export [目标] -o 目录` |
| `cpx abi-explain 包名` | `cpx explain 包名` |
| `cpx gc`、`cpx gc --purge-cache` | 先用 `cpx cache prune --dry-run` 或 `cpx cache clean --dry-run` 查看影响范围，核对后移除 `--dry-run` |

脚本需要同时禁止联网和改锁时使用 `--frozen`。只需禁止改锁时用 `--locked`，缺少材料时仍可按配置联网获取。
