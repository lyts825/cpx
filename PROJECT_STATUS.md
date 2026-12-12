# cpx 开发状态

## 2.3.0-dev.2 缺陷修复

本轮以 `790d61c` 为基线，状态为已完成。修复冻结同步、虚拟环境重放、预编译选择、脚本依赖编辑和跨平台元数据。源码对应本地标签 `v2.3.0-dev.2`。[版本记录](CHANGELOG.md#230-dev2-本地修复版--2026-12-12)

Windows x64 和 WSL Linux x86_64 均通过 `go vet ./...` 与 `go test -race -count=1 ./...`。补充生成工具配置修复后，两端再次通过静态检查和 CLI 竞态测试。打包版双向检查了交叉目标的主机工具、传递依赖和工作区宏，冻结锁文件逐字节一致。

Windows 打包版通过模板构建、测试、脚本编辑与环境修复。Linux 打包版在断网环境下验证了冻结同步、临时特性组合、测试依赖筛选和 `exec --with` 缓存重放。从空缓存和签名 SDK 离线 ZIP 创建环境时，ABI 不兼容的 `auto` 模式成功回退到锁定源码。`only` 模式在 ABI 不兼容时按预期失败。

三平台打包文件均通过 SHA-256 校验。macOS ARM64 仅完成交叉打包，尚未在原生系统运行。

## 2.3.0-dev.1 缺陷修复

本轮以 `fbdaed5` 为基线，状态为已完成。修复冻结源码回退、工作区 profile 的预编译选择，以及离线元数据和依赖查询。源码对应本地标签 `v2.3.0-dev.1`。[版本记录](CHANGELOG.md#230-dev1-本地修复版--2026-12-11)

Windows x64 和 WSL Linux x86_64 均通过 `go vet ./...` 和 `go test -race -count=1 ./...`。Windows 打包版通过模板工程的离线运行和冻结重放。Linux 打包版在隔离网络和空缓存下从 ZIP 完成签名 SDK 的 ABI 回退，锁文件逐字节一致。Linux 还验证了离线 `metadata` 的预编译选择，以及 `tree` 查询时跳过可选 SDK。

macOS ARM64 通过交叉打包，原生运行待验证。

## 2.3.0-dev 本地候选

开发基线为 `cc8fc38`。本轮合入 Phase 3 和 Phase 4 的本地实现。候选包含 Windows x64、Linux x86_64 和 macOS ARM64 可执行文件、六包离线镜像及 SHA-256 校验清单。macOS 制品来自交叉打包，正式版仍待原生门禁。

### Phase 3 CMake 与预编译

- `venv` 和 `export --cmake` 共用格式 1 安装清单生成适配文件。五个原配方保留旧快照，新增 spdlog 1.17.0 配方。
- Linux 使用未修改的上游 CMake 文件和 `-DSPDLOG_FMT_EXTERNAL=ON` 采集 SDK。搬移安装前缀后，独立工程仍能通过公开头文件、宏和 fmt 依赖编译并启动。Windows 和 Linux 都运行了原生配方的静态与动态 bundle。Linux 采集时尝试访问本地 HTTP 监听器，监听器收到 0 次请求。严格 venv 的 pkg-config 向消费端传递 spdlog 公开宏和 fmt 链接项。
- 签名原生 SDK 在更改警告、裁剪和调试信息后继续复用。更改 RTTI 后，`only` 返回 `{"field":"RTTI","expected":false,"actual":true}`。`auto` 从锁定源码构建。冷缓存回放保留原锁字节。`info` 和 `explain` 可读取最近的差异及处理决策。
- Windows 通过历史格式 1 和格式 2 锁的逐字节重放。Linux 从更新后的离线镜像冷启动两次，使用旧锁指定的 fmt 12.2.0#2。Windows 的外部 CMake 采集需要专用的 AppContainer 暂存，当前采集命令在 Windows 会拒绝启动。

### Phase 4 元数据与工具链

- `cpx metadata --format-version 1` 输出带 `schema_version` 的工作区、目标、依赖、宏和头目录，以及已选择的预编译与可用产物路径。
- Windows 和 Linux 实际编译 protobuf 3.21.12 的宿主 `protoc` 与目标运行库，并运行使用生成代码的程序。同一 Windows 构建也使用 GNU ABI 的宿主 `protoc` 生成源码，为 MSVC ABI 目标构建运行库并启动 bundle。将宿主换成 3.21.11 时，解析在构建前报告 `VERSION_CONFLICT`。
- `x86_64-pc-windows-msvc` 探测本机 Visual Studio LLVM、MSVC 头文件和库以及 Windows SDK。`MT`、`MD` 和 `MDd` 各通过冷构建和 bundle 启动。在第二个工作目录和独立冷缓存中重建，三种 CRT 的可执行文件分别逐字节相同。`MDd` 的分发清单标记为 `local-debug`。

Windows x64 和 WSL Linux x86_64 均通过 `go vet ./...` 和 `go test -race -count=1 ./...`。Windows 另通过搬移 SDK 后的外部 CMake 消费测试。

macOS ARM64 缺少原生执行环境。protobuf 生成、Seatbelt 断网和 bundle 启动仍待在 Apple Silicon 上验收。

## 2.1.0 开发中

基线为 `v2.0.0-rc.1`。已接入用户级 `default-registry`、`offline`、显式单源镜像优先，以及编译期公共源和 Ed25519 公钥。新增只读索引的 `search` 和 `info`。新索引保存包摘要，历史索引仍可读。

Windows x64 和 WSL Linux x86_64 通过 `go vet ./...` 和 `go test -race -count=1 ./...`。两端用临时签名的回环 HTTPS 源验证了选源、按包名添加后构建运行，以及索引查询。无依赖工程和全局离线调用均未访问测试源，索引查询未请求归档。正式公共源和根公钥尚未确定。Phase 1 仍缺 macOS ARM64 原生验收。

已实现 `cpx package`、`cpx publish` 和 `publish --dry-run` 的本地目录工作流。工作区依赖展平为发布约束，源码按清单筛选。独立消费验证检查公开头、链接、SDK 元数据和 CMake 桥接。标记为 `consumer-test` 的目标还会在独立消费工程中运行。

Windows x64 和 WSL Linux x86_64 实测了签名发布、静态库和带 C ABI 契约的动态库、私有头泄漏拒绝、升级后旧锁的空缓存重放，以及通过回环 HTTPS 源按包名添加并运行真实 fmt。用例保留原始锁字节和发布失败前的注册表状态。制包验证当前从指定的本地目录取得发布依赖。

2.1.0 正式放行待正式公共源验签和跨平台门禁。

## 2.0.0-rc.1

本地候选已完成。Phase 1 的正式版放行待验收。候选统一原生构建和编译器配置的工程入口，明确两种注册表制包命令，并让冻结重放始终断网。制品使用 Go 1.27.4 打包。

Windows x64 和 WSL Linux x86_64 各通过 42 次打包版 CLI 回归。两端还验证了双入口优先级、并发配置、CMake 原生 bundle 启动，以及显式离线配置外部 CMake 工具链。

两端的 `venv` 均成功用外部 CMake 构建并运行使用 fmt 和 nlohmann/json 的工程。WSL 还通过实际 `find_package(Threads)` 外部配置，以及五个精选库的 Make 和 pkg-config 构建运行。

带传递依赖的签名稀疏包从 1.0.0 升至 1.1.0 后，两端的新工程均选中新版。旧工程分别用当前稀疏目录和导出的 ZIP 从空缓存运行旧版。两次重放均保留原锁字节，测试监听器收到 0 次连接。Windows 还重放了 cpx 1.0.0 生成的格式 2 锁及对应的格式 1 测试样本。

Windows x64 和 WSL Linux x86_64 均通过 `go vet ./...` 和 `go test -race -count=1 ./...`。Windows 通过搬移 SDK 前缀后的外部 CMake 消费测试。WSL 使用实际 Zig 工具链确认编译、链接、归档及配置探针均受 seccomp 网络限制。

正式版放行仍需 macOS ARM64 原生执行、Seatbelt 下的工具子进程断网验证和独立 bundle 启动。当前仓库无已配置的远程地址。macOS ARM64 的交叉打包用于检查目标制品能否生成。

## 2.0.0-dev

以 `v1.2.0-rc.2` 为基线。命令迁移、锁与联网策略、单文件脚本、终端反馈及自动维护 IDE 数据均已实现并验收。验收条件包括全仓静态检查、竞态测试，以及打包版的 Windows 和 WSL Linux CLI 流程。兼容性与实测结论见[版本记录](CHANGELOG.md#200-dev-开发版--2026-12-07)。macOS ARM64 目前完成交叉打包，仍需真机运行。

虚拟环境以 `8a0ef40` 为基线，已通过 Windows x64 与 WSL Linux x86_64 的打包验收。改动保留在工作区，测试发行文件位于会话临时目录。macOS ARM64 完成交叉编译，真机待验证。[虚拟环境用法](README.md#虚拟环境)

自动配置编译器覆盖原生工程、CMake 和独立环境。Windows x64 与 WSL Linux x86_64 验证了实际编译、链接和运行，也验证了 CMake 对锁定 `fmt` 依赖的使用。macOS ARM64 完成交叉编译，真机待验证。[自动配置用法](README.md#自动配置编译器)

`CMakeLists.txt` 原生入口已接入 `build`、`run` 和编译器配置。Windows x64 和 WSL Linux x86_64 在 `PATH` 无 CMake、Ninja 时完成多目录 C/C++ 构建和运行，验证了 Release 配置、`-D`、缓存命中和行号诊断。WSL 用同一工程与 CMake 构建结果对照。macOS ARM64 完成交叉编译，真机待验证。[CMake 兼容范围](README.md#直接构建-cmake-工程)

## 1.2 开发记录

开发基线为 `v1.1.0-rc.1`（`1bcd2a9`），目标版本为 `1.2.0`。兼容性验证包含 `v1.0.0` 的清单和格式 1/2 历史锁。每阶段先完成单元与集成回归，再执行 `go vet ./...`、`go test -race -count=1 ./...` 和实际工具链验证。

| 里程碑 | 状态 | 交付边界 |
| --- | --- | --- |
| M1 日常构建与测试 | 已完成 | Windows/Linux 已通过全仓门禁及打包版离线回放，原生构建和导出接线见 `258710f` |
| M2 三方库配方 | 已完成 | Windows 和 Linux 均已构建 10 类配方用例，源码和锁见 `f0782ac`，构建与导出见 `927704c` |
| M3 在线注册表与离线导出 | 已完成 | HTTPS 自动下载、按锁补件、导出和冷缓存重放已在两端通过，见 `16c7a30` |
| M4 预编译与签名 | 已完成 | Windows 和 Linux 均通过预编译 SDK、直连依赖、签名与自助制包回放，见 `bbd7f11`、`9cd72a9` |
| M5 生成器与模块 | 已完成 | 生成器、汇编、PCH、模块、SDK 及 IDE 由 Windows/Linux 打包版验收，最终源码为 `9e14777` |

后续阶段依赖前一阶段通过门禁。Linux、Windows 和 macOS 的原生执行与交叉构建分别记录。最近一次发行候选的验收记录见[版本记录](CHANGELOG.md)。

## 1.2.0-rc.2 缺陷修补

本轮 Windows/Linux 候选验收已完成。修复源码为 `6d07085`。两端通过全仓静态检查、竞态测试和打包版离线回归。macOS ARM64 已交叉构建，正式发布仍待真机验收。[修复与验证记录](CHANGELOG.md#120-rc2-候选版--2026-12-06)

## M1 验收记录

- `4005684` 已接入 `--all-features` 和 `包名/*`。Windows 与 Linux 均已验证未登记组合的临时求解、冻结拒绝及锁文件字节保护。
- Linux x86_64 普通用户已使用带 seccomp 的开发版执行真实 Zig 编译、链接、归档和配置探针。工具进程及后代访问测试 HTTPS 服务的请求数为零。原 1.0.0 程序生成的格式 2 锁和旧格式 1 锁均已通过冻结回放。
- Windows 正式构建入口已通过 AppContainer 调用 LLVM-MinGW 编译与链接。两个不同工作目录使用独立冷缓存生成了 SHA-256 相同的 PE 可执行文件，程序内的头文件路径均为 `/cpx-src/include/config.h`。全仓 `go vet ./...` 和 `go test -race -count=1 ./...` 已通过。打包版通过 37 次 CLI 调用、历史冻结锁、配置矩阵、原地重复导出 SDK 及专门的超时进程树回归。
- Linux x86_64 已通过 `go vet ./...` 和启用真实 Zig 的 `go test -race -count=1 ./...`。并发测试进程通过文件握手互相确认，输出按目标排序，超时后未留下继续执行的后代。平台隔离入口已提交为 `f036293`。
- Windows 和 Linux 通过门禁后进入下一阶段。macOS ARM64 已通过交叉构建，正式 CI 包含从脚手架构建、测试和导出 SDK 的步骤。原生编译和工具进程断网验证留作正式发布门禁。

## M2 验收记录

- Windows LLVM-MinGW 和 Linux Zig 均通过 10 类离线用例，包括原始 cJSON 和 nlohmann/json 归档、裸 stb_image.h、zlib overlay、合成实现的菱形链接、组件选择、链接形态、测试依赖和配置头模板。两端均通过全仓 `go vet ./...` 和 `go test -race -count=1 ./...`。
- 原 1.0.0 离线锁仍可冻结重放。裸文件按路径及内容摘要锁定，更改锁中一个摘要会导致校验失败。来自 GitHub 的历史 PAX 归档直接按原始字节校验和解包。
- Linux 上的 Zig 已交叉生成 ARM64 Mach-O 对象及归档。调用 Objective-C 运行库的可执行文件仍需要相应的 Darwin 链接桩，macOS ARM64 原生运行留待正式发布验收。

## M3 验收记录

- 最终打包版在 Windows x64 和 WSL Linux x86_64 各通过 37 次 CLI 调用、22 个 HTTP/TCP 场景。Linux 以普通用户运行，网络命名空间仅有回环接口。双端 `go vet ./...` 和 `go test -race -count=1 ./...` 通过。
- 普通冻结、指定旧版 ZIP，以及导出目录和 ZIP 的空缓存冻结重放均记录到零连接。冻结补件在运行和测试时共请求 6 个锁定对象，完整矩阵导出包含 8 个对象。重放前后锁文件逐字节相同。1.0.0 的格式 1/2 历史锁在两端原生运行通过。
- 已验证默认拒绝未知 CA、已见版本和修订不能换料、损坏的下载不会发布、失败的添加或导出保留原文件，以及跨进程中断后按强 ETag 续传。macOS 原生验收仍在正式发布门禁内。

## M4 验收记录

- `bbd7f11` 接入直连归档、安装前缀、预编译变体、Ed25519 证据链和自助制包。`9cd72a9` 补齐历史无收据本地前缀的读取。用户侧信任根独立于注册表和离线镜像。
- Windows LLVM-MinGW 和 WSL Linux Zig 均已运行消费方程序及其独立 bundle。错目标、ABI 冲突和文件篡改均在发布前被拒绝。签名的预编译归档及其证明可通过空缓存 ZIP 冻结重放。Windows 下的外部 CMake 工程已分别链接搬移后的静态库和 DLL，并成功执行。
- 最终候选在 Windows 通过 47 次 CLI 调用（33 个场景），在 Linux 通过 46 次（32 个场景）。三类 ZIP 的空缓存冻结回放均为零连接。Windows 成功链接 1.1 的历史前缀，Linux 在匹配配置后成功链接 1.0 的历史前缀。两端冻结测试均保留原锁字节。
- 在完整代码上，两端 `go vet ./...`、`go test -race -count=1 ./...` 均通过。macOS ARM64 的 Go 程序已交叉构建，真机验收保留为正式发布门禁。

## M5 验收记录

- `222c330` 固定纯 Go 的 WASI 解释器并收录许可。`307a6db` 提供有指令预算的 Preview 1 执行环境。`64451f7` 将生成器、汇编、PCH 和模块编译接入构建图。
- Windows 和 Linux 均已运行由 Zig 编译的同一 WASI C 程序。两次生成的时钟值和随机字节相同。超出燃料、文件访问范围或宿主 I/O 预算时，执行会终止。
- `9e14777` 构建出的 Windows 和 Linux 候选各通过六组原生场景、69 次 CLI 调用。每端的 8 个失败场景均保留原锁和活动视图。Linux 在仅有回环接口的网络命名空间中以普通用户执行。两端全仓 `go vet ./...` 和 `go test -race -count=1 ./...` 通过。
- 两端各另用 10 次 CLI 调用验证发行 ZIP、空缓存添加 `curated/fmt`、构建和冻结重放。1.0.0 的格式 1/2 锁均以原字节完成冻结构建。README 模块示例在移动 SDK 并移走供应方源码后仍能构建并运行。
- 编译数据库中的生成器条目可重放原工作区选择。Windows 实际重放 PCH 与 C/C++ 编译命令，两份源文件通过 clangd 检查。Linux 已验证编译数据库中的 BMI 路径。
- Linux 主机使用经过摘要校验的 Darwin SDK，已交叉链接使用生成头、PCH、汇编和命名模块的 ARM64 Mach-O 可执行文件。第二次构建的九个动作全部命中。该证据覆盖交叉编译和链接，macOS 上的实际执行仍属于正式发布门禁。
