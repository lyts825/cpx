# 网络库使用指南

[配方与平台](README.md#packages) · [Wasm 限制](README.md#wasm-limits) · [应用库和示例](../README.md#libraries)

在 C++17 工程中按需安装。想先在本机试用，可以进入 [netnote 示例](../examples/netnote/README.md)运行 `cpx run --frozen`。它在回环地址上启动临时服务，用 HTTP 提交便笺，再通过 WebSocket 读回。

| 任务 | 安装命令 | 头文件 | 可用目标 |
| --- | --- | --- | --- |
| [解析 IP、端口和 CIDR 网段](#parse-ip) | `cpx add cpx/ip --offline` | [`<cpx/ip.hpp>`](ip/include/cpx/ip.hpp) | 原生、两种 Wasm |
| [组合地址、查询参数和表单](#build-url) | `cpx add cpx/url --offline` | [`<cpx/url.hpp>`](url/include/cpx/url.hpp) | 原生、两种 Wasm |
| [解析主机名，收发 TCP 和 UDP 数据](#net) | `cpx add cpx/net --offline` | [`<cpx/net.hpp>`](net/include/cpx/net.hpp) | 原生 |
| [请求 HTTP 或 HTTPS 接口](#http-client) | `cpx add cpx/http --offline` | [`<cpx/http.hpp>`](http/include/cpx/http.hpp) | 原生 |
| [收发 WebSocket 和安全 WebSocket 消息](#websocket-client) | `cpx add cpx/websocket --offline` | [`<cpx/websocket.hpp>`](websocket/include/cpx/websocket.hpp) | 原生 |
| [直接调用 Mbed TLS、X.509 或 PSA Crypto](#tls) | `cpx add cpx/mbedtls --offline` | `<mbedtls/ssl.h>`、`<psa/crypto.h>` | 原生 |

原生目标包括 Windows x64 的 LLVM-MinGW 和 LLVM MSVC ABI，以及 Linux x86_64 的 GNU ABI。`--offline` 控制依赖获取。程序运行时是否联网取决于应用代码。只处理地址和表单时，`ip` 和 `url` 都不会打开套接字或查询 DNS。

五个 cpx 库沿用 [`cpx::result<T>`](core/include/cpx/result.hpp)。先判断结果是否成功，再用 `*` 或 `->` 取值。失败时读取 `result.error().code`，必要时结合 `result.error().native` 定位底层错误。不同库的原生错误编号含义不同。

<a id="parse-ip"></a>

## 解析 IP 和网段

`ip::parse` 接受点分十进制 IPv4 和 IPv6 字面量。`ip::parse_endpoint` 还要求端口，IPv6 地址要加方括号。`parse_cidr` 清除地址中超出网络前缀的部分。

```cpp
#include <cpx/ip.hpp>

bool in_office_network() {
    auto subnet = cpx::ip::parse_cidr("192.0.2.17/24");
    auto peer = cpx::ip::parse_endpoint("192.0.2.80:443");
    return subnet && peer && subnet->contains(peer->host) && peer->port == 443;
}
```

这里的 `subnet->str()` 为 `192.0.2.0/24`。IPv4 和 IPv6 分开比较，IPv4 映射地址仍属于 IPv6。拒绝 `127.1`、带前导零的多位十进制数和带接口区域标识的 IPv6 字符串。解析监听端点时可使用端口 0，由操作系统分配端口。

<a id="build-url"></a>

## 构造 URL 和表单

`url::parse` 接受以 `http://`、`https://`、`ws://` 或 `wss://` 开头的绝对地址。主机可用 ASCII 域名或 IP，不接受内嵌用户名和密码。解析已有地址时，路径和查询中的非 ASCII 内容须先按字节转义。向 `append_segment` 和 `add_param` 传入原始文本即可。

```cpp
#include <cpx/url.hpp>

cpx::result<std::string> search_url() {
    auto url = cpx::url::parse("https://example.org/items#list");
    if (!url) return url.error();
    if (auto step = url->append_segment("a/b"); !step) return step.error();
    if (auto step = url->add_param("q", "C++ notes"); !step) return step.error();
    return url->str();
}
```

该函数返回 `https://example.org/items/a%2Fb?q=C%2B%2B%20notes#list`。`target()` 只包含路径和查询，发送 HTTP 请求时自动去掉片段。

- `params()` 和 `parse_query` 保留字面量 `+`。`parse_form` 将 `+` 解为一个空格，`encode_form` 按表单规则编码。分开的解析函数接收不含起始 `?` 的文本。
- `url::fields` 是有序键值对，能保留重复键和空值。解析时跳过空的 `&` 分段。
- URL 和编码后的表单各限 16 KiB。解析参数或生成表单时最多处理 1024 对。`append_segment` 拒绝空段、`.` 和 `..`。

<a id="http-client"></a>

## 请求 HTTP 接口

下面的函数向指定地址提交表单。调用方既可读取成功结果，也可检查 404、429 等响应的正文和响应头。

```cpp
#include <cpx/http.hpp>
#include <chrono>

cpx::result<cpx::http::response> submit(std::string_view endpoint) {
    cpx::http::options opts;
    opts.timeout = std::chrono::seconds(3);
    opts.max_bytes = 1024 * 1024;
    opts.headers.emplace_back("Accept", "application/json");
    return cpx::http::post_form(endpoint, {{"task", "review + send"}}, opts);
}
```

| 操作 | 行为 |
| --- | --- |
| `get(uri)`、`head(uri)` | 获取响应或只取响应头 |
| `post(uri, body)`、`post_json(uri, json)`、`post_form(uri, fields)` | 发送原始字节、已序列化的 JSON 或表单。后两种会设置 `Content-Type`，调用方不要重复设置 |
| `request(method, uri, body, opts)` | 支持大写 GET、HEAD、POST、PUT、PATCH、DELETE、OPTIONS。GET 和 HEAD 要求正文为空 |
| `reply->status`、`reply->ok()` | 有效 HTTP 响应均保留状态码。`ok()` 对 200 至 299 返回真 |
| `reply->header("Retry-After")`、`reply->headers` | 前者忽略名称大小写，返回首个值或 `std::nullopt`。后者保留重复字段 |

各便捷函数的最后一个参数均可传入 `options`。默认超时 10 秒，响应正文上限 8 MiB。超时必须大于 0 且不超过 24 小时，`max_bytes` 必须大于 0。正文按原始字节返回，不自动解压。响应过大时返回 `errc::too_large`。一次请求使用一条独立连接，不自动跟随重定向。若要跳转，先检查目的地址，再决定是否携带凭据。

自定义头最多 100 个，名称和值合计最多 64 KiB。传输层管理 `Host`、`Content-Length`、`Connection` 和 `Upgrade` 等字段。带换行的字段会被拒绝。

<a id="websocket-client"></a>

## 收发 WebSocket 消息

`websocket::client` 连接 `ws://` 或 `wss://` 地址。地址不能带 `#` 片段。握手使用 `websocket::options`，配置项与 `http::options` 相同。下面的函数需要一个能返回消息的服务端。

```cpp
#include <cpx/websocket.hpp>

cpx::result<cpx::websocket::message> exchange_note(std::string_view uri) {
    auto client = cpx::websocket::client::connect(uri);
    if (!client) return client.error();
    auto sent = client->send_text("ready");
    if (!sent) return sent.error();
    auto reply = client->receive();
    client->close();
    return reply;
}
```

- `send_text` 检查 UTF-8。`send_binary` 接受任意字节，包括 `NUL`。`max_bytes` 限制单条消息收发的字节数。超出上限的来信会关闭连接。
- `receive` 返回一条消息。`type` 为 `kind::text` 或 `kind::binary` 时，从 `data` 取内容。收到关闭帧时，`kind::closed` 携带 `close_code` 和关闭原因 `data`。
- 读等待超时后，可通过 `websocket::timed_out(reply.error())` 判断，再在原连接上继续接收。超时按读写等待计算，不限制整条连接的寿命。一个客户端对象一次只执行一个操作。

<a id="tls"></a>

## HTTPS 和 WSS 证书

`http` 和 `websocket` 会引入 `cpp-httplib` 和 [Mbed TLS 4.1.2](mbedtls/upstream.toml)，并传递编译宏和系统库。默认启用服务器证书和主机名校验，使用系统信任根。连接内部服务时，可将私有根证书的 PEM 文本赋给 `opts.ca_pem`。它只替换该次请求或连接使用的信任根，大小上限为 4 MiB。请使用证书中列出的主机名。给明文 HTTP 或 WS 传入根证书会返回参数错误。

只需原始 HTTP/1.1 服务端时可单独安装 `cpx/cpp-httplib`。该配方单独使用时不启用 TLS。同一程序若有多个翻译单元引用 `<httplib.h>`，请让它们使用相同的 TLS 配置。直接使用 `cpx/mbedtls` 时，一个静态库包含 TLS、X.509 和 TF-PSA-Crypto。Windows 使用系统同步原语，Linux 使用 pthread。

<a id="net"></a>

## TCP、UDP 和域名解析

`net::tcp_listener::listen()` 和 `net::udp_socket::bind()` 默认绑定 `127.0.0.1:0`，可用 `local()` 读取实际端口。下面的函数在本机发送一个 UDP 数据报。

```cpp
#include <cpx/net.hpp>

cpx::result<cpx::net::datagram> local_message() {
    auto receiver = cpx::net::udp_socket::bind();
    if (!receiver) return receiver.error();
    auto sender = cpx::net::udp_socket::bind();
    if (!sender) return sender.error();
    auto address = receiver->local();
    if (!address) return address.error();
    auto sent = sender->send_to(*address, "ready");
    if (!sent) return sent.error();
    return receiver->receive(1024);
}
```

| 接口 | 约定 |
| --- | --- |
| `net::resolve(host, port)` | 返回去重的 IPv4、IPv6 端点。传入 IP 字面量可跳过系统名称解析。远端端口须为 1 至 65535 |
| `net::tcp_stream::connect(host, port)` | 依次尝试解析结果，多个候选地址共享连接时限。也可以传入 `ip::endpoint` |
| `tcp_listener::accept`、`tcp_stream::write_all` | 前者接收连接，后者写入所有字节。写入中断后关闭该流，避免重试时重复发送部分内容 |
| `tcp_stream::read_some`、`read_exact` | 前者成功返回空串表示对端正常结束发送。后者要求读满，读取部分数据后失败会关闭该流。单次最多读取 16 MiB |
| `udp_socket::receive` | 返回 `from` 和 `data`。空数据报有效。若数据报超出接收容量，返回 `errc::too_large`，不返回被截断的数据。单个数据报最多 65,507 字节 |

连接、接收和发送操作最后可传入 `std::chrono::milliseconds`。默认 5 秒，有效范围为 1 毫秒至 24 小时。`net::timed_out(error)` 可区分超时和其他故障。系统名称解析是同步操作，不能靠套接字超时限制 DNS 等待时间。同一套接字一次只执行一个操作，可将不同连接交给不同线程。

`net` 使用独立版 Asio。已有工程若直接依赖 Asio 1.38.2 修订 1，可运行 `cpx lock --upgrade-package asio --offline` 切换到修订 2，在 LLVM-MinGW 上启用线程支持。原锁文件仍可重放。

## 接入外部工程

在 [cpx 虚拟环境](../docs/environments.md#external-cmake)中使用 CMake 时，按需导入目标，例如 `find_package(cpx_http CONFIG REQUIRED)` 和 `target_link_libraries(myapp PRIVATE cpx_http::http)`。使用 pkg-config 静态链接时加上 `--static`，以便带入系统库。

```sh
cpx exec -- pkg-config --static --cflags --libs cpx-net cpx-websocket
```

所有包的 CMake 目标和 pkg-config 模块名见[注册表目录](README.md#packages)。
