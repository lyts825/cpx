# 从源码构建和验证 cpx

[cpx 首页](../README.md) · [命令速查](commands.md) · [故障排查](commands.md#troubleshooting)

本页供维护者使用。构建普通 C/C++ 工程只需[对应平台的 cpx 程序](../README.md#quick-start)。本地打包后还要验签并检查回归结果。公开发布状态以[版本索引](../CHANGELOG.md#versions)为准。

[从源码重建发行文件](#build) · [核对打包内容](#contents) · [发行签名和回归验收](#verification)

<a id="build"></a>

## 从源码重建发行文件

从仓库根目录执行，使用 Python 3.11 或更高版本。引导脚本将 Go 1.27.4 安装在 `.bootstrap/go/`。首次准备依赖需要联网。下列两组命令按当前主机任选一组。

### Windows PowerShell

```powershell
py -3 scripts/bootstrap_go.py
.\.bootstrap\go\bin\go.exe mod download
.\.bootstrap\go\bin\go.exe mod verify
py -3 scripts/fetch_posix.py linux-amd64
py -3 scripts/package.py --platform windows-amd64 --fetch-windows --prepare
py -3 scripts/make_registry.py --fetch
py -3 scripts/package.py --fetch-registry --fetch-wasi --with-wasi-sdk --with-light --with-cross
```

### Linux

```sh
python3 scripts/bootstrap_go.py
./.bootstrap/go/bin/go mod download
./.bootstrap/go/bin/go mod verify
python3 scripts/fetch_posix.py linux-amd64
python3 scripts/package.py --platform windows-amd64 --fetch-windows --prepare
python3 scripts/make_registry.py --fetch
python3 scripts/package.py --fetch-registry --fetch-wasi --with-wasi-sdk --with-light --with-cross
```

<a id="contents"></a>

## 核对打包内容

[打包脚本](../scripts/package.py)读取 [`internal/version/VERSION`](../internal/version/VERSION)，向 `dist/<软件版本>/` 写入两端的完整程序、轻量版、`cpx-vm`、四个工具链包、两份注册表 ZIP、两份 WASI SDK 和 `SHA256SUMS`。

如需保留同版本的已有文件，用 `--dist <新目录>` 指定独立的输出目录。单平台可指定 `--platform windows-amd64` 或 `--platform linux-amd64`。按需省略 `--with-light`、`--with-cross` 或 `--fetch-wasi --with-wasi-sdk`。

上游工具归档位于 `.bootstrap/`。Windows 交叉编译包还使用 Linux 的 Zig 归档和[固定的目标运行库](../release/cross.json)。

在 Linux x86_64 上用 Python 3.12 或更高版本和 GNU objcopy 2.46 执行 `python3 scripts/prepare_linux_sysroot.py`，可生成并核对 `.bootstrap/cpx-linux-sysroot.tar`。仓库内的固定副本和 Linux 私有共享运行库位于 `release/runtime/linux-amd64/`。共享运行库可用 `python3 scripts/fetch_posix.py linux-amd64 --build-linux-runtime` 重建。

制作脚本使用 `go.mod` 固定版本的纯 Go Zstandard 编码器。工具链原始归档、精选源码和 Go 模块备齐后，可断网重复制作。

默认打包会生成 `cpx-registry.zip` 并将同一快照嵌入两端管理器。`--no-bundled-registry` 可关闭快照。生产地址与独立信任根须通过 `--official-registry-url` 和 `--official-registry-key` 同时指定。前者为 HTTPS 根地址，后者为原始 32 字节 Ed25519 公钥的标准 Base64。生产模式要求验签，并关闭内置快照回退。

<a id="verification"></a>

## 发行签名和回归验收

使用与目标版本一致的可信源码验证发行文件。签名在独立受控的发行目录完成，私钥须放在目录外。接收者需要从独立渠道获得公钥。

下面的命令在 Linux 下使用项目私有的 Go。只验证已有发行文件时，跳过签名步骤。

| 变量 | 传入的值 |
| --- | --- |
| `DIST` | 待签名或验证的发行目录路径 |
| `SIGNING_KEY` | Ed25519 私钥文件路径，文件使用 PKCS#8 PEM 格式 |
| `PUBLIC_KEY` | 经独立渠道核对的 32 字节 Ed25519 公钥的 Base64 字符串 |

### 签名

```sh
./.bootstrap/go/bin/go run ./scripts/releaseauth sign --dir "$DIST" --sign-key "$SIGNING_KEY"
```

### 验证整套文件或单个文件

```sh
./.bootstrap/go/bin/go run ./scripts/releaseauth verify --dir "$DIST" --public-key "$PUBLIC_KEY"
./.bootstrap/go/bin/go run ./scripts/releaseauth verify --dir "$DIST" --public-key "$PUBLIC_KEY" --file cpx-linux-amd64
```

签名覆盖软件版本和 `SHA256SUMS` 的精确内容，生成 `SHA256SUMS.sig`。整套校验逐项读取清单所列文件。单文件校验需要该文件和两份清单文件。已签名目录不能直接重新打包。

### 运行回归检查

Git 只保存 [`release/verification.json`](../release/verification.json) 中的版本、摘要、文件数和套件名。先将项目私有 Go 的 `bin` 目录加入 `PATH`。

1. 质量维护者在本地测试材料齐全的机器上运行 `python3 scripts/release_gate.py pack ../verification.zip --update-pin`。更新前确认需要变更固定摘要。
2. 在干净检出中运行 `python3 scripts/release_gate.py verify ../verification.zip`。需要竞态检测时加 `--race`。
3. CI 通过 `CPX_TEST_PACK_URL` 获取指定的 HTTPS 压缩包，地址中可用 `{sha256}`。缺少测试包、摘要错误、套件没有实际通过用例或出现失败都会阻止验收。
