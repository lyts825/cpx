# 用 cpx/fault 处理可恢复错误

[配方与平台](README.md#packages) · [Wasm 限制](README.md#wasm-limits) · [应用库和示例](../README.md#libraries)

`cpx/fault` 是一个独立的 C++17 头文件库。函数用 `cpx::outcome<T, E...>` 声明成功值和错误域，调用方可以恢复、补充原因或直接返回失败。普通返回会执行局部对象的析构函数。关闭 C++ 异常和 RTTI 时，这条路径仍可用。

在工程目录运行以下命令。只包含 `<cpx/fault.hpp>` 就能使用核心接口，无需其他 cpx 包。

```sh
cpx add cpx/fault --offline
```

使用独立源码 ZIP 时，解压后将其中的 `include` 目录加入头文件搜索路径。使用 cpx 环境的外部 CMake 工程可用 `find_package(cpx_fault CONFIG REQUIRED)`，链接 `cpx_fault::fault`。pkg-config 模块名为 `cpx-fault`。

[入门示例](#example) · [处理方式](#handling) · [诊断开销](#diagnostics) · [接入 C++](#integration) · [跨 C 或 DLL 边界](#c-abi)

<a id="example"></a>

## 只在端口缺失时使用默认值

下面的程序用 `std::optional<int>` 表示配置中是否提供端口。缺失时使用 8080。显式提供 0 或超过上限的值时，调用方会收到错误。

```cpp
#include <cpx/fault.hpp>
#include <cstdio>
#include <optional>

enum class config_errc { missing = 1, out_of_range };

template<> struct cpx::fault::domain<config_errc> {
    static constexpr std::uint32_t id = 0x44454d01;
    static constexpr std::string_view name = "demo.config";
};

using port_result = cpx::outcome<int, config_errc>;

port_result read_port(std::optional<int> input) {
    if (!input) return cpx::fail(config_errc::missing);
    if (*input < 1 || *input > 65535)
        return CPX_FAIL(config_errc::out_of_range)
            .field("key", "server.port").context("Expected 1..65535");
    return *input;
}

port_result server_port(std::optional<int> input) {
    CPX_TRY(port, read_port(input)
        .recover<config_errc::missing>([] { return 8080; }));
    return port;
}

int main() {
    auto fallback = server_port(std::nullopt);
    if (fallback) std::printf("port=%d\n", *fallback);
    auto invalid = server_port(0);
    if (const auto* error = invalid.error_if()) {
        std::fprintf(stderr, "%s\n", cpx::fault::describe(*error).c_str());
        return 2;
    }
}
```

程序先输出 `port=8080`，再向标准错误流写入 `demo.config:2`、出错位置、键名、范围和传播位置，以状态 2 退出。只需要用枚举类型区分错误时，可以省略 `domain` 特化。未注册的错误域在文本中显示为 `unregistered`，导出到 C 接口时会触发编译错误。

<a id="handling"></a>

## 选择处理方式

一个错误域对应一个 `enum class`。底层类型的整个取值范围须能放进 `int64_t`。即使两个枚举的成员值相同，它们也属于不同的域。返回类型可以列出多个域，例见[结算程序](../examples/checkout/src/main.cpp)。

| 目的 | 写法与行为 |
| --- | --- |
| 返回成功 | `return value`。无值成功使用 `outcome<void, E...>` 和 `return {}`。可用 `std::in_place` 原位构造成功值 |
| 返回失败 | `cpx::fail(code, native)` 保留原生编号，`native` 默认为 0。`CPX_FAIL(code, native)` 还记录创建位置 |
| 传播 | `CPX_TRY(name, expression)` 只求值一次，成功时移出值，失败时补充调用位置并返回。`CPX_TRYV(expression)` 用于无值操作 |
| 按错误码恢复 | `recover<code>(handler)` 只处理指定成员。处理函数可接收 `const error_type&` 或无参数，返回替代值或同一结果类型。无值操作也可返回 `void` |
| 串联 | `and_then(f)` 只在成功时调用 `f`。下一步返回的 `outcome` 必须覆盖前一步的全部错误域 |
| 分派 | `match(on_value, on_error)` 将值或具体枚举交给回调。多个错误域可用 `cpx::fault::handlers` 组合重载。各分支返回类型必须一致 |
| 检查详情 | 先判断 `if (result)`，或用 `value_if()`、`error_if()` 取指针。用 `error.is<code>()` 判断成员，`error.get_if<E>()` 查询错误域 |
| 翻译错误 | `CPX_FAIL(app_errc::invalid).cause(low.error())` 用业务错误作为主错误，保留底层原因的快照 |

`CPX_TRY` 展开为多条语句，在 `if` 和循环体中要加花括号。若不使用宏，可直接分支或使用 `and_then`。编译器会检查传播的错误域是否齐全。`[[nodiscard]]` 提醒调用方检查结果，是否将该警告视为错误由工程决定。

下面的 `match` 将两种数值相同的错误映射到不同退出码。编译器检查每个错误域都有可调用的分支。同一枚举内部的不同成员由应用自行区分。

```cpp
#include <cpx/fault.hpp>

enum class file_errc { missing = 1 };
enum class data_errc { invalid = 1 };

int exit_code(const cpx::outcome<void, file_errc, data_errc>& result) {
    return result.match([] { return 0; }, cpx::fault::handlers(
        [](file_errc) { return 2; },
        [](data_errc) { return 3; }
    ));
}
```

读取错误分支的值或成功分支的错误会调用 `std::abort()`，包括误用 `*`、`->`、`value()` 和 `error()`。结果可按所存类型的能力复制或移动构造，禁用整体赋值。对于只可移动的值，用临时结果或 `std::move(r)` 调用 `recover` 和 `and_then`。回调和成功值自身抛出的异常仍按 C++ 规则处理。

<a id="diagnostics"></a>

## 控制诊断开销

创建失败时可传入 `cpx::fault::mode`。例如 `cpx::fail(code, native, cpx::fault::mode::minimal)`。传播时沿用原来的模式。

| 模式 | 记录内容 |
| --- | --- |
| `minimal` | 只保留错误域、错误码和原生编号。忽略附加信息，不分配诊断存储 |
| `standard` | 默认模式。按需保存上下文、字段、原因和位置。位置包含文件名和行号 |
| `diagnostic` | 另存函数名。可在支持的平台上主动采集原生调用栈 |

库在成功和只返回错误码时不申请诊断存储。第一次添加详情时申请一块内存，一条错误链最多容纳 16 项和 768 字节文本。`context`、`field`、`at` 各占一项，`cause` 占一项并复制已有详情。容量不足或分配失败时保留主错误和原生编号，`truncated()` 返回 `true`。精简模式仍会求值传给函数的参数，热路径上应避免预先拼接字符串。

移动会转移存储。复制带详情的错误会尝试另行分配，可用于在线程之间传递独立副本。`for_each` 按记录顺序提供 `entry`，其中的字符串视图仅在所属错误对象存活且未修改时有效。`depth` 为 0 表示主错误的详情，大于 0 表示嵌套原因。遍历期间不要移动或修改所属对象。

读取 `entry.type` 可以区分四类记录。`context` 在 `text` 中保存说明，`field` 在 `key` 和 `text` 中保存键值。`location` 的 `key`、`number` 和 `text` 分别为文件名、行号和可选的函数名。`cause` 的 `key` 和 `number` 是原错误域的名称与编号，`code` 和 `native` 保留原始错误码和系统编号。

在输出位置调用 `cpx::fault::describe(error)` 生成文本。它会转义控制字符和无效 UTF-8 字节。格式化、原生栈符号解析及用户代码可自行分配内存。避免把密钥或原始请求体放入上下文，尤其注意第三方异常的 `what()` 内容。

<a id="integration"></a>

## 接入现有 C++ 工程

已有的 `cpx::result<T>` 接口保持不变。需要哪种转换就引入对应头文件。

| 入口 | 依赖和限制 |
| --- | --- |
| `<cpx/fault_result.hpp>` | 添加 `cpx/core`。`from_result(r)` 转为 `outcome<T, cpx::errc>`。`to_result(r)` 只接受这个单域类型，保留错误码和原生编号，丢弃详情。若把 `errc::ok` 错装为失败，映射为 `errc::invalid_data`，防止事务意外提交 |
| `<cpx/fault_diag.hpp>` | 添加 `cpx/diag`。用 `return cpx::fault::diagnostic(r.error(), "CHECKOUT").json().exit(2)` 输出单条 JSON 记录，`detail` 保存人类可读的错误链。省略 `.json()` 输出文本 |
| `cpx::fault::from_error_code(ec)` | 将 `std::error_code` 转为无值结果。成功码返回成功，失败时保留原生编号，并按模式附加错误类别名 |
| `cpx::fault::to_expected(r)` 和 `from_expected(r)` | `CPX_FAULT_HAS_EXPECTED` 为 1 时可用。与 `std::expected<T, failure<E...>>` 双向转换，也可导入以作用域枚举为错误类型的 `std::expected` |
| `<cpx/fault_stack.hpp>` | `CPX_FAULT_HAS_STACKTRACE` 为 1 时可在 `diagnostic` 模式调用 `cpx::fault::attach_stack(error, 6)`。采集当前调用位置，默认最多六帧。不可用或记录未完成时返回 `false`。本次使用 GCC 15 的 C++23 构建额外链接了 `-lstdc++exp` |

需要兼容抛异常的第三方库时，在调用边界使用 `cpx::capture`。它支持有值或无值的可调用对象，也能接收工作线程传回的 `std::exception_ptr`。空异常指针表示成功。

```cpp
#include <cpx/fault.hpp>
#include <string>

#if CPX_FAULT_HAS_EXCEPTIONS
auto parse_legacy(const std::string& text) {
    return cpx::capture([&] { return std::stoi(text); });
}
#endif
```

`std::bad_alloc` 映射为 `exception_errc::allocation`，强制使用精简模式。`std::system_error` 映射为 `system`，保留原生编号。其他 `std::exception` 映射为 `standard`，未知类型映射为 `unknown`。默认模式会复制可用的异常消息。该转换不会保留原始异常对象。

两种 Wasm 目标都关闭异常，`CPX_FAULT_HAS_EXCEPTIONS` 为 0，`capture` 不参与编译。应用可继续使用显式失败、恢复和逻辑传播位置。库无法恢复 `noexcept` 违约导致的终止、进程崩溃或 Wasm 陷阱。

<a id="c-abi"></a>

## 跨 C 或 DLL 边界

在 C 中包含 `<cpx/fault.h>`。接口双方约定使用 `cpx_fault_status_v1*` 传递状态。`cpx_fault_status` 是当前别名。三字段依次为 `int64_t code`、`uint32_t domain` 和 `int32_t native`。在本库支持的目标上结构体占 16 字节。跨文件或网络传输时应另行约定字节序和版本。

全零代表成功，C 侧用 `cpx_fault_ok()` 构造，用 `cpx_fault_is_ok(s)` 判断。非零域中可以使用数值 0 作为错误码。应用须为每个跨边界的枚举指定稳定且唯一的非零域编号，保持枚举成员的数值稳定。库已使用 `0x43505801`、`0x43505802` 和 `0x43505803` 表示状态校验、原生异常和 `core`。

C++ 侧用 `error.status()` 导出主错误。接收时调用 `cpx::fault::from_status<config_errc>(s)`，也可以列出多个允许的域。域不匹配、非法零域或超出枚举底层类型范围会返回 `status_errc::invalid`。范围内的未知数值会保留，应用在 `switch` 中应处理未知值。状态不携带字符串、对象指针、成功值或调用栈，接口应另行传递成功值。
