# 用 cpx 读取和保存应用设置

[全部示例](../../README.md#libraries) · [工程清单](cpx.toml) · [源代码](src/main.cpp)

在本目录运行命令。示例曾用 cpx 3.0.0-dev.5 验证。原生程序只需本机管理器。要构建 Wasm，请先准备[本机的 WASI SDK 35](../../docs/wasm.md#quick-start)。

## 预览配置

```sh
cpx run --frozen
cpx run --env-name ci --frozen
cpx run --env-name ci --frozen -- --file local.toml --set server.port=9080
```

未设置 `SETTINGS_THEME` 时，三次输出如下。

```jsonl
{"port":8080,"saves":0,"theme":"light"}
{"port":8443,"saves":0,"theme":"light"}
{"port":9080,"saves":0,"theme":"dark"}
```

[默认配置](assets/config/default.toml)给出浅色主题和端口 8080。`ci` 选择 `release` 构建配置，[内置 JSON](assets/config/release.json)将端口改为 8443。[外部文件](input/local.toml)将主题改为深色，端口改为 9000。最后一条命令再用 `--set` 把端口改为 9080。

预览使用内存库。下列两条命令在 Wasm 中读取相同的文件。`input` 是[清单](cpx.toml)声明的目录名，宿主目录在运行时选择。

```sh
cpx run --env-name portable --frozen --allow-dir input=./input -- --file local.toml
cpx run --env-name parallel --frozen --max-threads 1 --allow-dir input=./input -- --file local.toml
```

要让环境变量覆盖主题，在当前终端将 `SETTINGS_THEME` 设为 `light` 或 `dark`。原生应用直接读取该变量，Wasm 应用还需显式传入。

```sh
cpx run --env-name portable --frozen --allow-env SETTINGS_THEME
```

## 保存设置和读取副本

首次保存前创建专用的 `store` 目录。不要映射已有业务数据目录。

```sh
mkdir store
cpx run --env-name ci --frozen -- save --set display.theme=dark
cpx run --env-name portable --frozen --allow-manage-dir store=./store -- save --set server.port=9200
```

每次 `save` 将**本次解析得到的完整配置**写入 `store/settings.db`，同时递增 `saves`。从空库开始，第二次保存后计数为 2。表中字段与版本号在同一事务内更新。请先等上一个程序退出，再用另一种运行方式访问这个文件。

所有写入程序退出、回滚日志处理完毕后，将独立副本放在 `input/settings.db`。以下操作以目标文件尚不存在为前提。

| 终端 | 复制命令 |
| --- | --- |
| PowerShell | `Copy-Item -LiteralPath ./store/settings.db -Destination ./input/settings.db` |
| Linux | `cp -n store/settings.db input/settings.db` |

```sh
cpx run --env-name ci --frozen -- snapshot
cpx run --env-name portable --frozen --allow-dir input=./input -- snapshot
```

`snapshot` 按不可变模式只读打开副本。读取期间请勿修改它。这个模式只导出数据库中的值，不重新解析设置。

## 排查错误

```sh
cpx run --env-name portable --frozen -- save --json-errors
```

这条命令故意省去 `store` 的授权。应用向标准错误流输出 `STORE_UNAVAILABLE`，返回 3。管理器会额外报告启动后的非零退出。要让宿主脚本取得应用退出码，可检查 `cpx::project::command::child_exit`。

| 应用退出码 | 含义 |
| --- | --- |
| 0 | 已输出设置 |
| 2 | 命令、文件、端口或主题无效 |
| 3 | 无法打开数据库、保存设置或读取快照 |
| 4 | 无法导出或输出 JSON |

## 生成分发目录

[release.cpp](release.cpp) 是单文件宿主脚本，先核验锁文件，再冻结构建指定环境。它会输出程序路径，分发目录同时包含 `bundle.json`、`sbom.spdx.json` 和许可文件。

```sh
cpx run release.cpp --offline
cpx run release.cpp --offline -- portable
cpx run release.cpp --offline -- parallel
```

[应用源码](src/main.cpp)展示 `config`、`store` 与 `diag` 的组合用法。[库接口指南](../../ports/LIBRARIES.md)还给出了跨环境比对、文件授权和诊断输出的例子。
