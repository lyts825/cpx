# cpx

cpx 是原生 C 和 C++ 的包管理与构建工具。发行文件内置编译器、链接器、归档器和目标系统头文件。首次构建时，cpx 将工具链解包到用户缓存。

## 下载 1.0.0

| 平台 | 文件 |
| --- | --- |
| Windows x64 | `cpx-windows-amd64.exe` |
| Linux x86_64（glibc） | `cpx-linux-amd64` |

从 [GitHub Release](https://github.com/lyts825/cpx/releases/tag/v1.0.0) 下载对应的可执行文件。使用 `SHA256SUMS` 核对文件摘要。要在离线环境使用精选第三方库，同时下载 `cpx-offline-registry.zip`。

项目在 Windows x64 和 Linux x86_64 上开发、验证和发布。

## 创建并运行工程

将可执行文件放在当前目录。Windows PowerShell 执行以下命令。

```powershell
$cpx = (Resolve-Path .\cpx-windows-amd64.exe).Path
& $cpx init hello
Set-Location hello
& $cpx run
```

Linux 执行以下命令。

```sh
chmod +x ./cpx-linux-amd64
cpx="$PWD/cpx-linux-amd64"
"$cpx" init hello
cd hello
"$cpx" run
```

运行成功会输出 `Hello from hello!`。用 `cpx test` 运行工程测试。用 `cpx --help` 查看命令。

- [使用指南和源码构建](USAGE.md)
- [精选配方与依赖许可](ports/README.md)
- [版本记录](CHANGELOG.md)
- [历史设计文档](DESIGN.md)
