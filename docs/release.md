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
py -3 -B scripts/fetch_release_runtime.py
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
python3 -B scripts/fetch_release_runtime.py
python3 scripts/package.py --platform windows-amd64 --fetch-windows --prepare
python3 scripts/make_registry.py --fetch
python3 scripts/package.py --fetch-registry --fetch-wasi --with-wasi-sdk --with-light --with-cross
```

<a id="contents"></a>

## 核对打包内容

[打包脚本](../scripts/package.py)读取 [`internal/version/VERSION`](../internal/version/VERSION)，向 `dist/<软件版本>/` 写入两端的完整程序、轻量版、`cpx-vm`、四个工具链包、两份注册表 ZIP、两份 WASI SDK 和 `SHA256SUMS`。

如需保留同版本的已有文件，用 `--dist <新目录>` 指定独立的输出目录。单平台可指定 `--platform windows-amd64` 或 `--platform linux-amd64`。按需省略 `--with-light`、`--with-cross` 或 `--fetch-wasi --with-wasi-sdk`。

上游工具归档位于 `.bootstrap/`。Windows 交叉编译包还使用 Linux 的 Zig 归档和[固定的目标运行库](../release/cross.json)。

### Linux 运行时输入

`cpx-linux-sysroot.tar` 和 `libcpx-cxx.so` 作为 [GitHub Releases](https://github.com/lyts825/cpx/releases) 附件分发。需要重建发行包时，将两份文件放到 `release/runtime/linux-amd64/`。也可以运行 `python3 -B scripts/fetch_release_runtime.py --release-tag <标签>`，从提供这两份附件的发行版下载。

首次迁移期间，省略 `--release-tag` 会从固定的历史提交取得同一份输入。脚本复用已存在的本地文件，下载时验证长度和 SHA-256。打包脚本按 [`release/cross.json`](../release/cross.json) 和 [`release/linux-amd64.json`](../release/linux-amd64.json) 再次核对摘要。

也可在 Linux x86_64 上重建。在配有 Python 3.12 或更高版本和 GNU objcopy 2.46 的环境中，用 `python3 scripts/prepare_linux_sysroot.py` 生成 `.bootstrap/cpx-linux-sysroot.tar`，再复制到上述目录。用 `python3 scripts/fetch_posix.py linux-amd64 --build-linux-runtime` 重建共享库，并将通过校验的文件放入同一目录。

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

Git 只保存 [`release/verification.json`](../release/verification.json) 中的版本、摘要、文件数和套件名。测试源码和 Wasm 样例保存在私有验证包中。请勿把验证包提交到 Git 或上传为公开附件。

**本地验证**　将项目私有 Go 的 `bin` 目录加入 `PATH`，在对应版本的干净检出中运行 `python3 scripts/release_gate.py verify ../verification.zip`。需要竞态检测时加 `--race`。本地命令会显示失败详情。

**更新验证包**　仅在输入变化时，由维护者在测试材料齐全的可信机器上执行以下步骤。先用 GitHub CLI 登录有权限管理环境密钥的账户。

1. 运行 `python3 scripts/release_gate.py pack ../verification.zip --update-pin`，使用空闲的输出路径，核对清单变化。
2. 按上面的命令验证新包。确认 GitHub Actions 环境 `cpx-verification-main` 仅允许分支 `main` 和标签 `v*`。
3. 运行 `python3 scripts/release_gate.py upload ../verification.zip --repo lyts825/cpx`。脚本按 SHA-256 区分验证包，压缩后通过 GitHub CLI 加密分片。上传成功后再推送新清单。旧版本仍需重跑时保留对应的密钥。

拉取请求和普通开发分支运行公开的构建、静态检查和离线检查。受信任的分支和标签还要在 Windows 和 Linux 上还原验证包并执行回归，Linux 启用竞态检测。缺片、摘要或清单不符、测试失败、任一必需套件没有实际通过的用例，都会阻止打包。

**定位失败用例**　公开日志用 `case` 标识顶层用例，值为用例函数名的 SHA-256 前 12 个小写十六进制字符。`hints` 只列出可识别的行号和预设错误类别。请在本机用同一份验证包复现，查看完整输出。
