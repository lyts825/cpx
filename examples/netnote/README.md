# 在本机收发一条便笺

[全部示例](../../README.md#libraries) · [工程清单](cpx.toml) · [源代码](src/main.cpp)

在本目录运行以下命令。这个 C++17 示例使用原生目标，曾用 cpx 3.0.0-dev.13 验证。所有连接都使用 `127.0.0.1` 和系统分配的临时端口，无需启动其他服务。

```sh
cpx run --frozen
cpx run --frozen -- web "待办 + 复核 & 归档"
cpx run --frozen -- tcp "明天开会"
cpx run --frozen -- udp "任务完成"
```

预期输出如下。

```text
web | Build #42 + review
web | 待办 + 复核 & 归档
tcp | 明天开会
udp | 任务完成
```

## 三种传输方式

| 模式 | 发送 | 接收 |
| --- | --- | --- |
| `web`（默认） | `http::post_form` 把正文写入 `POST /notes`。服务端解析表单，将便笺暂存在内存中，返回 201 | 客户端订阅 `ws://127.0.0.1:<端口>/latest`，通过 WebSocket 读取一条 UTF-8 消息 |
| `tcp` | `tcp_stream::connect` 连接本机监听端口，`write_all` 发送全文 | `read_exact` 按已知字节数读取。实际协议要约定消息边界 |
| `udp` | `udp_socket::send_to` 发送一个数据报 | `receive` 读取发送端地址和正文。UDP 不保证送达 |

正文长度为 1 至 4096 个 UTF-8 字节。正文以 `-` 开头时，用 `cpx run --frozen -- web -- "-提醒"`。程序核对收到的内容，成功返回 0，传输失败或内容不符返回 1，命令行参数错误返回 2。程序退出后不保存便笺。示例没有身份验证，演示时请用非敏感文本。

## 打包与交叉编译

在当前平台运行 `cpx build --release --bundle --sbom --frozen`，生成程序、依赖清单和许可证。锁文件还包含 Windows 到 Linux、Linux 到 Windows 的两条交叉构建记录。准备好[对应主机的交叉工具链](../../docs/toolchains.md#cross-compilation)后，在 Windows 上加 `--target x86_64-unknown-linux-gnu`，在 Linux 上加 `--target x86_64-w64-windows-gnu`。把生成的程序包复制到目标系统运行。

[查看源码](src/main.cpp) · [网络库使用指南](../../ports/NETWORK.md)
