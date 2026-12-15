# 用 C++ 记录数据并导出压缩快照

[全部示例](../../README.md#libraries) · [工程清单](cpx.toml) · [源代码](src/main.cpp)

`ledger` 在 Windows x64 和 Linux x86_64 上使用同一份源码和锁文件。无需参数即可看到 `count=2 total=42`。此时两条数据只保存在内存中。

## 从源码运行

示例曾用 cpx 3.0.0-dev.3 验证。把 `cpx` 或 `cpx.exe` 加入 `PATH`，按[工具链说明](../../docs/wasm.md#quick-start)准备本机的 WASI SDK 35 归档。进入含有 `cpx.toml` 的目录运行下列命令。

```sh
cpx fetch --all-targets --frozen
cpx run --env-name portable --frozen
cpx run --env-name parallel --frozen
cpx run --env-name ci --frozen
```

`portable` 和 `parallel` 分别生成单线程和多线程 Wasm。`ci` 生成当前系统的原生程序。多线程 Wasm 需要支持 SSE4.1 的处理器和允许映射可执行内存的宿主。下文使用多线程目标，单线程场景可将 `parallel` 换成 `portable`。

## 写入两条记录

在新的示例目录里运行。每次 `add` 都会追加一条记录。金额使用 32 位有符号整数，备注使用 1 至 128 字节的 UTF-8 文本。

```sh
mkdir data
cpx run --env-name parallel --frozen --allow-manage-dir store=./data -- add 20 茶
cpx run --env-name parallel --frozen --allow-manage-dir store=./data -- add 22 面包
cpx run --env-name parallel --frozen --allow-manage-dir store=./data -- report
```

第三次执行应输出 `count=2 total=42`。数据库保存在 `data/ledger.db`。SQLite 使用事务日志和锁文件，程序需要在指定目录创建和移除这些文件。请只授权专用目录。

## 查询快照并导出 JSON

先创建快照目录和输出目录。

```sh
mkdir snapshot
mkdir out
```

等待所有写入程序正常退出，确认数据库不再变化，再复制文件。Linux 使用 `cp data/ledger.db snapshot/ledger.db`，PowerShell 使用 `Copy-Item -LiteralPath data/ledger.db -Destination snapshot/ledger.db`。然后执行查询和导出。

```sh
cpx run --env-name parallel --frozen --allow-dir input=./snapshot -- snapshot
cpx run --env-name parallel --frozen --allow-dir input=./snapshot --allow-write-dir out=./out -- export
```

程序按写入顺序导出 `out/ledger.json.zst`，重复导出会覆盖同名文件。解压后得到 `[{"amount":20,"note":"茶"},{"amount":22,"note":"面包"}]`。为了限制内存占用，示例每次最多导出 4096 条记录。多线程目标在工作线程中执行 Zstd 压缩，主线程同时计算原始 JSON 的 XXH3 校验值。应用至少需要两个活跃线程名额。

`snapshot` 和 `export` 使用 [SQLite 的 `immutable=1` 参数](https://www.sqlite.org/uri.html)。此模式跳过锁和变更检测，只适用于保持不变的快照。对仍会更新的数据库使用 `report`。示例的原生目标直接读写工作目录中的文件，目录授权参数仅用于 Wasm。

## 生成分发目录

```sh
cpx build --env-name parallel --frozen --bundle --sbom
```

将 `.cpx/dist/wasm32-wasip1-threads/release/ledger/` 整个目录复制到另一台主机，保留模块、`ledger.wasm.json`、许可证和物料清单。用目标主机的 `cpx-vm` 运行模块。独立运行器的权限选项放在模块路径之前，应用参数直接放在路径之后。

```sh
cpx-vm ledger.wasm
cpx-vm --allow-manage-dir store=./data ledger.wasm report
```
