# 精选离线注册表

## 包与构建范围

注册表名为 `curated`。各包的 `port.toml` 记录版本和配方修订。fmt 和 nlohmann-json 使用修订 4，均声明最低 C++11。zstd、zlib 和 cJSON 使用修订 3。这五个包均声明 CMake 和 pkg-config 导出名。3.0 套件从新修订开始维护，旧索引与配方保留在原版本中。旧工程的更新步骤见[迁移说明](../README.md#从-2x-迁移到-30)。

| 包 | 原生构建范围 | 许可证文件 |
| --- | --- | --- |
| `zstd` 1.5.7 | 单线程静态库，包含压缩、解压和字典训练。关闭独立汇编和旧格式解码。公开 `zstd.h`、`zstd_errors.h` 和 `zdict.h`。 | `LICENSE`、`COPYING` |
| `fmt` 12.2.0 | 由 `format.cc` 和 `os.cc` 编译成静态库，包含 C++ 格式化和文件接口。 | `LICENSE` |
| `nlohmann-json` 3.12.0 | 纯头文件库，使用上游发布标签中的合并版 `nlohmann/json.hpp` 和 `nlohmann/json_fwd.hpp`。 | `LICENSE.MIT` |
| `zlib` 1.4.0 | 静态库，包含 DEFLATE 压缩、解压和 gzip 文件接口。公开 `zlib.h` 和 `zconf.h`。上游标签为 `v1.4`。 | `LICENSE` |
| `cjson` 1.7.19 | 由 `cJSON.c` 编译成静态库，公开 `cjson/cJSON.h`。配方补丁接入头文件和链接探针，检测 `locale.h` 和 `localeconv()`。 | `LICENSE` |

spdlog 1.17.0 使用配方修订 2。配方保留上游 CMake 文件，使用外部 fmt 12.2.0，公开 `SPDLOG_FMT_EXTERNAL` 与 `SPDLOG_COMPILED_LIB`。Windows 的 DLL 变体公开 `SPDLOG_SHARED_LIB`。[spdlog 上游版本](https://github.com/gabime/spdlog/releases/tag/v1.17.0)

六份配方声明 Windows x64 和 Linux x86_64 原生目标，三元组列在 `port.toml`。原生驱动编译归档中的源码。cJSON 的探针生成私有 `cjson_config.h`。两个探针都通过时，小数点由 `localeconv()` 取得，否则使用 `.`。

## 重建离线套件

使用 Python 3.11 或更新版本，在项目根目录运行以下命令。构建脚本从各包的 `upstream.toml` 读取归档地址、固定摘要、文件清单和许可证位置。

```text
python scripts/make_registry.py --fetch
```

命令将归档缓存到 `.bootstrap/registry-downloads`，在 `dist/<软件版本>/` 中生成镜像目录和 ZIP。版本取自 `internal/version/VERSION`。离线重建时先准备同名上游归档，运行命令时省略 `--fetch`。通过 `--downloads` 可指定另一个缓存目录。构建和安装时，`--registry-dir` 既能接受镜像目录，也能直接读取发行 ZIP。

新版 ZIP 内含 `.cpx-mirror.json`，列出各文件的 SHA-256。热导入会核对原 ZIP 中的清单和磁盘镜像。仍可导入不带文件清单且配方兼容的旧 ZIP，首次使用时须预留临时磁盘空间。管理器将输入 ZIP 限为 2 GiB、单项展开限为 1 GiB、累计展开限为 8 GiB，另检查中央目录、条目数和压缩比。

镜像中的源码对象可用 ZIP、`.tar.gz`、`.tar.xz` 或 `.tar.zst`。原始归档和物化后的源码树各有 SHA-256，格式根据内容识别。解码器内置于发行文件。XZ 输入上限为 128 MiB，其他源码归档最多 2 GiB。XZ 字典和 Zstandard 窗口至多 64 MiB。单个源文件限 1 GiB，整棵物化树限 8 GiB，含头部及填充的 tar 解码流最多 9 GiB。损坏、截断或末尾附加了非法数据的归档会在发布源码树前被拒绝。

0.3.0 交付 ZIP 的外层 Deflate 使用 Python 3.14.4 随附的 zlib-ng 生成。在 Python 3.12.10 和 zlib 1.3.1 下重建，32 个成员各自的 SHA-256 和注册表快照摘要均相同，外层 ZIP 摘要不同。需要逐字节复制作好的 ZIP 时，使用相同的维护端压缩实现。

## 更新配方

升级时核对上游文件清单、线程开关、汇编和生成文件。更新 `upstream.toml` 中的标签、归档摘要和选入文件，再更新 `port.toml` 的版本或修订。生成器在摘要不匹配时报告实际摘要。对照上游内容确认变更后，用实际摘要更新源码树和镜像归档的固定值。

配方补丁放在 `patches/<SHA-256>.patch`，按 `source.patches` 的顺序应用。补丁文件随配方进入镜像并单独核对摘要。`source.tree-sha256` 指补丁前的源码树，`source.patched-tree-sha256` 指应用全部配方补丁后的源码树。

重新生成套件后，使用同一份锁文件在 Windows 和 Linux 上构建。样例用 zlib 和 zstd 分别压缩并解压输入，用 nlohmann-json 和 cJSON 解析同一值，再用 fmt 输出结果。升级 zstd 后还要核对字典训练接口。
