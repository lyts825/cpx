# cpx 日常工具库

[配方与平台](README.md#packages) · [Wasm 限制](README.md#wasm-limits) · [应用库和示例](../README.md#libraries)

## 按任务选库

这七个库从 cpx 3.0.0-dev.8 开始随默认源提供，版本均为 `0.1.0`。`args` 当前为修订 2，其他六个库为修订 1。它们提供 C++17 头文件，支持 Windows、Linux 和两种 Wasm 目标。

| 任务 | 安装名 | 头文件 |
| --- | --- | --- |
| [读取开关、选项和位置参数](#args) | `cpx/args` | [process_args.hpp](args/include/cpx/process_args.hpp)、[args.hpp](args/include/cpx/args.hpp) |
| [清洗 UTF-8 文件，合并写法不同的名称](#text) | `cpx/text` | [text.hpp](text/include/cpx/text.hpp) |
| [从一组相对路径中筛选文件](#glob) | `cpx/glob` | [glob.hpp](glob/include/cpx/glob.hpp) |
| [计算星期、周一和月末](#date) | `cpx/date` | [date.hpp](date/include/cpx/date.hpp) |
| [精确累加工时、数量或金额](#decimal) | `cpx/decimal` | [decimal.hpp](decimal/include/cpx/decimal.hpp) |
| [按列名读表，导出 CSV、TSV 或 Markdown](#table) | `cpx/table` | [table.hpp](table/include/cpx/table.hpp) |
| [转换二进制数据和 URL 参数](#codec) | `cpx/codec` | [codec.hpp](codec/include/cpx/codec.hpp) |

在已有工程中运行 `cpx add cpx/table cpx/date cpx/decimal --offline`，可一次添加三个库。只需试用时，把下文任一完整代码块保存为 `sample.cpp`，然后运行 `cpx run sample.cpp --offline`。每段代码顶部都声明了所需的包。

可能失败的操作返回 [`cpx::result<T>`](core/include/cpx/result.hpp)。先检查结果，再用 `*` 或 `->` 读取。失败时从 `error().code` 取错误码。外部工程的 CMake 目标和 pkg-config 模块见[配方表](README.md)。[工时汇总示例](../examples/worklog/README.md)展示了七个库如何配合。

<a id="args"></a>

## 解析命令行参数

`args` 支持长选项、单字母短选项和 `--` 分隔符。运行 `cpx run sample.cpp --offline -- -v -t docs --tag=weekly report.csv`，程序输出两个标签和一个文件名。

```cpp
// /// cpx
// dependencies = ["cpx/args"]
// ///
#include <cpx/process_args.hpp>
#include <cstdio>

int main(int argc, char** argv) {
    using cpx::args::kind;
    cpx::args::issue problem;
    auto args = cpx::args::parse_main(argc, argv, {
        {"verbose", 'v'}, {"out", 'o', kind::value}, {"tag", 't', kind::many}
    }, &problem);
    if (!args) {
        std::fprintf(stderr, "argument %d  %.*s\n", problem.index,
                     static_cast<int>(problem.message.size()), problem.message.data());
        return 2;
    }
    if (args->has("verbose"))
        for (const auto& tag : args->values("tag")) std::puts(tag.c_str());
    for (const auto& file : args->positionals()) std::puts(file.c_str());
}
```

`main` 入口使用修订 2 的 `parse_main`。在 Windows 上，它从系统读取当前进程的宽字符命令行，再把参数转换为 UTF-8。这样可以传入中文路径，如 `--out "本周 报表.csv"`。在 Linux 和 Wasm 上，它直接解析传入的参数。自行构造或修改过参数数组时，包含 `<cpx/args.hpp>`，调用 `parse`，它按原字节处理传入的数组。

- `flag` 是默认类型。`value` 接受一个值，`many` 允许重复。未声明的选项、缺值、重复的单值选项或开关都会导致解析失败。
- `get("out")` 返回最后一个值的可选视图。`--out=` 表示空字符串。`values("tag")` 保留输入顺序。视图和引用依赖解析结果的生命周期。
- 可合并短选项，如 `-vtweekly`。选项值可以是负数，如 `--tag -25`。以连字符开头的文件名可写成 `--out=-draft`。应用收到的 `--` 之后都是位置参数。

<a id="text"></a>

## 清洗文本和分组

`text::clean` 检查 UTF-8，移除开头的一个 BOM，并把 CRLF 和单独的 CR 转成 LF。`trim` 去掉两端的 Unicode 空白。`nfc` 统一组合字符的写法。

```cpp
// /// cpx
// dependencies = ["cpx/text"]
// ///
#include <cpx/text.hpp>
#include <cstdio>

int main() {
    auto lines = cpx::text::clean(" ＣＰＸ \r\ncpx");
    if (!lines) return 1;
    auto labels = cpx::text::split(*lines, "\n");
    if (!labels) return 1;
    for (const auto& label : *labels) {
        auto key = cpx::text::key(label);
        if (!key) return 1;
        std::puts(key->c_str());
    }
}
```

示例输出两行 `cpx`。`key` 先做 NFKC 大小写折叠，再去除两端空白。全角和半角、大小写不同的名称可能得到相同的键。按业务需要决定是否合并，展示时保留原文。`split` 按完整分隔串切分，保留空字段。默认最多返回 100,000 段，超限返回 `too_large`。

<a id="glob"></a>

## 筛选相对路径

`glob` 匹配调用方给出的路径，区分大小写。`*` 匹配同一段中的任意多个字符，`?` 匹配一个 Unicode 码点。`**` 必须独占一段，可匹配零级或多级目录。

```cpp
// /// cpx
// dependencies = ["cpx/glob"]
// ///
#include <cpx/glob.hpp>
#include <cstdio>

int main() {
    auto filter = cpx::glob::compile("data/**/?.csv");
    if (!filter) return 1;
    auto files = filter->select({"data/周.csv", "data/2026/a.csv", "data/ab.csv"});
    for (const auto& file : files) std::puts(file.c_str());
}
```

示例选中前两个文件。路径使用 `/` 分隔，最长 4096 字节。模式和路径都要使用合法 UTF-8。绝对路径、空段、`.`、`..`、反斜杠、冒号和空字符均无效。`compile` 拒绝无效模式，`matches` 对无效路径返回 `false`。`select` 保持原顺序。

`glob` 不访问磁盘。需要查看目录时，先用 `cpx::fs::dir(...).list()` 取得名称。该操作只列出一层，匹配 `**` 也不会自动读取子目录。

<a id="date"></a>

## 计算日期

`date::parse` 接受四位年、两位月和两位日，范围为 `0001-01-01` 至 `9999-12-31`。也可用 `date::make(年, 月, 日)` 构造日期。日期按公历计算，不读取系统时间和时区。

```cpp
// /// cpx
// dependencies = ["cpx/date"]
// ///
#include <cpx/date.hpp>
#include <cstdio>

int main() {
    auto day = cpx::date::parse("2024-03-31");
    if (!day) return 1;
    auto previous = day->add_months(-1);
    if (!previous) return 1;
    std::puts(day->start_of_week().str().c_str());
    std::puts(previous->str().c_str());
}
```

结果为 `2024-03-25` 和 `2024-02-29`。`weekday()` 用 1 至 7 表示周一至周日。`add_months` 在目标月缺少同一天时取月末。`add_days` 接受正负天数。`a.days_until(b)` 计算从 a 到 b 的天数，b 早于 a 时结果为负。日期偏移超出范围时返回 `too_large`。

<a id="decimal"></a>

## 累加定点小数

`decimal::fixed<N>` 用有符号 64 位整数保存数值。`N` 指定小数位数，范围为 0 至 18。下面的结果为 `1.30`。

```cpp
// /// cpx
// dependencies = ["cpx/decimal"]
// ///
#include <cpx/decimal.hpp>
#include <cstdio>

int main() {
    using hours = cpx::decimal::fixed<2>;
    auto a = hours::parse("1.20");
    auto b = hours::parse("0.1");
    if (!a || !b) return 1;
    auto sum = a->add(*b);
    if (!sum) return 1;
    std::puts(sum->str().c_str());
}
```

`parse` 接受可选的正负号和十进制数字。小数点两侧都必须有数字。输入不能含空白、千位分隔符和指数。`from_units(130)` 对两位小数表示 `1.30`，`units()` 返回底层整数 130。

`add`、`subtract` 使用相同小数位数。`multiply` 和 `divide` 接受整数因子。溢出返回 `too_large`，除数为零返回 `invalid_argument`。`parse` 和 `divide` 的第二个参数可以指定 `cpx::decimal::rounding`。

| 模式 | 规则 | 把 `1.245` 保留两位 |
| --- | --- | --- |
| `exact` | 默认值。只允许舍去多余的零 | `invalid_data` |
| `toward_zero` | 向零截断 | `1.24` |
| `half_away` | 取最近值，正好一半时远离零 | `1.25` |
| `half_even` | 取最近值，正好一半时末位取偶数 | `1.24` |

<a id="table"></a>

## 读取和导出表格

`table::parse` 读取带表头的 UTF-8 文本。默认分隔符为逗号，制表符用 `'\t'`。首条非空记录是表头。空白列名和重复列名会导致读取失败。列名按原文精确匹配，`column` 返回从 0 开始的下标。

```cpp
// /// cpx
// dependencies = ["cpx/table"]
// ///
#include <cpx/table.hpp>
#include <cstdio>

int main() {
    cpx::table::issue problem;
    auto data = cpx::table::parse("name,hours\n\"UI, review\",1.25\n", ',', &problem);
    if (!data) {
        std::fprintf(stderr, "record %zu column %zu\n", problem.record, problem.column);
        return 1;
    }
    auto hours = data->column("hours");
    if (!hours) return 1;
    for (const auto& row : data->rows()) std::puts(row[*hours].c_str());
    std::fputs(data->markdown().c_str(), stdout);
}
```

- 输入可以带 UTF-8 BOM。空行会跳过。字段中的分隔符和换行须放入双引号内，连续两个双引号表示一个双引号。程序保留引号内的换行。
- 遇到无效 UTF-8、空字符、列数不符或引号错误时，解析停止。`issue` 中的记录号和列号从 1 开始，表头算第 1 条。引号内换行不会增加记录号。0 表示错误不属于某一条记录或列。
- `table::sheet::make({"name", "hours"})` 创建空表。`append({"Docs", "2.50"})` 加入一行，失败时保留原表。`header()` 和 `rows()` 返回只读引用。
- `csv()` 用 CRLF 分行，`tsv()` 和 `markdown()` 用 LF 分行。Markdown 输出转义竖线和 HTML 特殊字符，把单元格内的换行写成 `<br>`。
- CSV 和 TSV 默认保留原值。传入 `table::formulas::prefix_apostrophe` 时，若去除两端空白后的首字符为 `=`、`+`、`-` 或 `@`，输出会在原值前加单引号。首字符是制表符或换行符时也会加。负数会受影响，按用途选择。

`limits` 默认为 16 MiB、100,000 行数据、256 列和 500,000 个单元格。字节上限分别约束输入和累计字段内容。单元格数包含表头。向 `parse` 的第四个参数或 `sheet::make` 的第二个参数传入自定义限制即可调整。需要分批读取大文件时，使用 [`csv-parser`](README.md#data-and-images)。

<a id="codec"></a>

## 转换编码

`codec` 的输入和返回值都按字节计长，允许内含零字节。下面的输出为 `A%2BB%20%2F%20C`。

```cpp
// /// cpx
// dependencies = ["cpx/codec"]
// ///
#include <cpx/codec.hpp>
#include <cstdio>

int main() {
    auto escaped = cpx::codec::percent_encode("A+B / C");
    std::puts(escaped.c_str());
    auto data = cpx::codec::base64_decode("QQBC");
    if (!data || data->size() != 3) return 1;
    return cpx::codec::hex_encode(*data) == "410042" ? 0 : 1;
}
```

| 函数 | 输入约定 |
| --- | --- |
| `hex_encode`、`hex_decode` | 编码输出小写。解码接受大小写，长度须为偶数 |
| `percent_encode`、`percent_decode` | 用于单个 URL 组成部分。空格编码为 `%20`，解码保留字面量 `+` |
| `base64_encode`、`base64_decode` | 默认采用标准字母表和规范的 `=` 填充。第二个参数传 `cpx::codec::alphabet::url` 时使用无填充的 Base64url |

解码会拒绝非法数字、不完整的转义和非规范 Base64。解码结果有大小限制时，把最大字节数传给 `hex_decode`、`percent_decode` 的第二个参数，或 `base64_decode` 的第三个参数。
