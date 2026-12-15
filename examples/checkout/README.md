# 计算折扣后的应付金额

这个 C++17 示例用 [cpx/fault](../../ports/FAULT.md) 区分缺省参数、输入错误和计算错误。金额用 `decimal::fixed<2>` 表示，须非负且可以精确到分。省略折扣时按零处理，明确传入的错误金额会返回失败。

在本目录使用 cpx Team 3.0.0-team.1 运行以下命令。工程沿用 3.0.0-dev.10 的[锁文件](cpx.lock)。按[共享缓存说明](../../README.md#team-共享编译缓存)核对公钥后，还可执行 `cpx build --env-name ci --frozen --shared-cache --json` 检查命中情况。

```sh
cpx run --env-name ci --frozen -- 12.50 2.25
cpx run --env-name ci --frozen -- 12.50
cpx run --env-name ci --frozen -- 12.50 0.001
```

第一条命令输出 `total=10.25`，第二条输出 `total=12.50`。第三条命令会失败。标准错误流中的 `CHECKOUT` 记录包含 `checkout:2`、`argument=discount` 和 `caused by cpx.core:8`，分别指向金额错误、折扣参数和底层解析失败。若折扣超过原价，会得到 `checkout:3`。

[主程序](src/main.cpp) 用 `from_result` 接收十进制库的错误，用 `cause` 保存原始原因。`recover<checkout_errc::missing_discount>` 只恢复缺省折扣。`CPX_TRY` 在其他失败发生时提前返回，`main` 统一输出 JSON。

要用[本机已有的编译器](../../README.md#使用本机已有的编译器)重放同一份锁文件，可运行 `cpx run --compiler auto --env-name ci --frozen -- 12.50 2.25`。本次选择不会改变工程绑定。

准备好[本机 WASI SDK](../../README.md#用同一份源码运行原生程序和-wasm) 后，同一份代码可直接构建为两种 Wasm 模块。这个示例无需挂载目录或传入环境变量。

```sh
cpx run --env-name portable --frozen -- 12.50 2.25
cpx run --env-name parallel --frozen -- 12.50 2.25
cpx run --env-name portable --frozen --diagnostic-format json -- 12.50 0.001
```

最后一条命令演示如何区分应用和管理器的退出状态。应用返回 2，管理器 `cpx run` 返回 5。管理器的 JSON 诊断将应用状态记为 `child_exit`。
