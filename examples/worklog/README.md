# 按周汇总工时

[全部示例](../../README.md#libraries) · [工程清单](cpx.toml) · [源代码](src/main.cpp)

## 生成第一份报表

在本目录运行以下命令。这个 C++17 示例曾用 cpx 3.0.0-dev.8 验证。原生构建只需本机的 cpx。

```sh
cpx run --frozen
```

程序从 [team-a.csv](input/team-a.csv) 和 [team-b.csv](input/team-b.csv) 读取六条记录。两份文件的列顺序不同。项目名 `Portal` 和 ` portal ` 会合并，结果如下。

```text
| week | project | entries | hours |
| --- | --- | --- | --- |
| 2026-12-07 | Design, review | 1 | 1.50 |
| 2026-12-07 | Portal | 2 | 1.75 |
| 2026-12-07 | 文档 | 2 | 3.75 |
| 2026-12-14 | Portal | 1 | 0.75 |
|  | Total | 6 | 7.75 |
```

第一条命令筛选 12 月 9 日所在周，得到 7.00 小时。第二条命令只汇总 A 组，得到 4.50 小时。模式要加引号，避免终端先展开文件名。

```sh
cpx run --frozen -- --week 2026-12-09 --format csv
cpx run --frozen -- --match "team-a*.csv" --format tsv
```

## 读取自己的文件

原生程序默认读取当前目录的 `input`。可用 `--input` 指定已有目录。例如，同时汇总两种格式时运行以下命令。

```sh
cpx run --frozen -- --input ./input --match "*.csv" --match "*.tsv"
```

目录名和模式可以包含中文。假设文件名为 `周表 A.csv`，所在目录为 `本周 数据`，可运行 `cpx run --frozen -- --input "本周 数据" --match "周表*.csv"`。

- 文件使用 UTF-8，可以带 BOM。首条非空记录必须包含 `date`、`project` 和 `hours`。列顺序任意，可有其他列。按列名原文匹配。
- 日期格式为 `YYYY-MM-DD`。工时使用十进制，单条记录允许 0.00 至 24.00 小时。超过两位的小数部分只能是零。
- 程序按文件名顺序读取记录。项目名按 Unicode 兼容规范化和大小写折叠后的键分组，展示首次遇到的名称，去掉首尾空白。项目名中含逗号时用双引号括起。
- `--match` 只筛选当前目录下的名称，区分大小写。默认匹配 `*.csv`。同一文件命中多个模式也只读取一次。以 `.tsv` 结尾的文件按制表符分列，其他文件按逗号分列。
- 周一是每周第一天。程序先校验每条记录，再按周筛选。没有文件匹配时报告错误。文件匹配但所选周没有记录时，合计为 0.00 小时。

## 保存与传输

默认只输出 Markdown。要保存文件，先创建 `out` 目录，再加 `--save`。

```sh
mkdir out
cpx run --frozen -- --save --format csv
cpx run --frozen -- --week 2026-12-09 --format tsv --base64
```

`--save` 会原子替换 `out/weekly.md`、`out/weekly.csv` 或 `out/weekly.tsv` 中与格式对应的文件。读取或校验失败时保留旧报表。CSV 和 TSV 启用 `prefix_apostrophe`，对以公式标记开头的项目名加单引号。`--base64` 只改变标准输出的编码，文件仍按所选格式保存。

## 运行 Wasm

构建时需要[本机 WASI SDK 35](../../docs/wasm.md#quick-start)。[工程清单](cpx.toml)声明了可选的输入和输出目录。用运行器参数选择宿主目录。对 Wasm 程序使用 `--allow-dir`，应用的 `--input` 只供原生程序使用。

```sh
cpx run --env-name portable --frozen --allow-dir input=./input
cpx run --env-name parallel --frozen --max-threads 1 --allow-dir input=./input -- --week 2026-12-09
```

保存报表前，先创建专用的 `out` 目录。临时文件替换需要目录管理权限。

```sh
cpx run --env-name portable --frozen --allow-dir input=./input --allow-manage-dir out=./out -- --save --format csv
```

[主程序](src/main.cpp)使用 `args` 读取选项，`fs` 和 `glob` 选择输入，`table` 读写表格，`text` 生成分组键，`date` 和 `decimal` 计算周别与工时，`codec` 处理输出编码。错误由 `diag` 写到标准错误流。
