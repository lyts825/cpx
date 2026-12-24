# Kaede

Kaede 用于构建、测试、运行和分发 C/C++ 工程。它用 kaede.toml 声明工程，用 kaede.lock 固定依赖。Windows 和 Linux 完整版自带原生工具链，支持按锁文件离线构建。

## 安装与使用

从 [GitHub Releases](https://github.com/lyts825/kaede/releases) 下载已发布版本。使用同版 SHA256SUMS 校验下载文件，完整解压，再把目录加入 PATH。

```sh
kaede version
kaede init hello
cd hello
kae run --offline
kaede test --frozen
```

**kae** 与 **kaede** 使用相同参数和退出码。Windows 包提供 **kae.cmd**，Unix 便携包提供指向主程序的软链接。

```sh
kaede build --help
kaede tree fmt
kaede lock --check --offline
kaede sync --ide-only
kaede export --help
```

已有工程迁移时，先备份原清单、锁文件和本地配置，再使用 **kaede.toml** 与 **kaede.lock**。环境变量使用 **KAEDE_*** 前缀，构建状态保存在 **.kaede/**。C++ 包标识与头文件仍可使用 **cpx/**。

## 从源码构建

准备 Go 1.27.4，再运行以下命令。Windows 上将输出文件名设为 **kaede.exe**。

```sh
go build -o kaede ./cmd/kaede
```

发行构建使用 Python 3.11 或更新版本。**python scripts/fetch_release_runtime.py** 从 **linux-runtime-v1** Release 获取并校验 Linux 运行时。**python scripts/package.py --help** 列出工具链准备和便携包选项。
