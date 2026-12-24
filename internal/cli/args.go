package cli

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"kaede/internal/model"
	"kaede/internal/toolchain"
	"kaede/internal/wasirun"
)

// command 为命令解析、帮助页和 Shell 补全提供同一份声明。flags 只列允许的选项键，
// 取值形式由选项规格表定义。
type command struct {
	name, group, usage, description string
	flags, notes, examples          string
	subcommands                     []command
}

// projectFlags 提供工程、缓存、仓库和目标选项。后续片段保留开头的空格，
// 保证拼接后仍可按空白拆分出独立选项。
const projectFlags = "project cache-dir registry-dir target"

// matrixFlags 把特性与条件作为同一组选项复用，
// 使构建、查询和准备依赖使用相同的矩阵选择入口。
const matrixFlags = " features all-features no-default-features condition"

// lockNetFlags 组合锁定策略与联网策略，选项之间的互斥关系在解析完一条命令后统一检查。
const lockNetFlags = " locked frozen offline fetch"

// graphFlags 汇集读取目标依赖图所需的公共参数，再由各命令补充专属筛选或输出选项。
const graphFlags = projectFlags + matrixFlags + lockNetFlags + " quiet workspace-package env-name"

// buildFlags 在依赖图选择之上增加编译配置、工具链检查和并发度，供需要生成产物的命令共用。
const buildFlags = graphFlags + " profile release verify-toolchain verbose jobs allow-native-tools prebuilt"

// compilerFlags 供编译器自检和版本管理复用。
// 可能获取新工具链的子命令还会单独添加下载与来源选项。
const compilerFlags = "project target cache-dir profile release workspace-package env-name offline frozen quiet verbose verify-toolchain compiler json"

// commands 按帮助页显示顺序登记命令和选项。子命令各自声明 flags，
// 避免把同组其他操作的权限或输入选项一并开放。
var commands = []command{
	{
		name: "init", group: "项目与依赖",
		usage:       "init [目录|脚本文件] [选项]",
		description: "创建或初始化 C/C++ 工程、工作区或单文件脚本",
		flags:       "lib c shared header-only workspace portable threads script edition quiet",
		notes:       "省略目录时在当前目录初始化工程并保留已有文件；传入 --script 时创建带 // /// cpx 内联元数据的单文件脚本。",
		examples:    "kaede init hello\nkaede init hello --portable\nkaede init workers --threads\nkaede init --lib\nkaede init math --c --shared\nkaede init --script demo.cpp",
	},
	{
		name: "add", group: "项目与依赖",
		usage:       "add <[注册表/]包名[@约束]>... [选项]\n      kaede add [包名[@约束]] --path <目录> [选项]\n      kaede add --script <文件> <[注册表/]包名[@约束]>... [选项]",
		description: "添加或更新直接依赖并刷新锁文件（默认幂等）",
		flags:       projectFlags + " package public optional features when path dev script offline fetch quiet json env no-sync-env",
		notes:       "默认幂等：重复添加已有依赖时直接更新其约束、特性或来源。在工作区子目录运行时自动识别当前成员包。\n支持 pkg@^1.2、pkg>=1.2、pkg==1.2.0 等约束写法。传入 --script 时直接编辑源码顶部的 // /// cpx 块。",
		examples:    "kaede add spdlog\nkaede add zlib --when os=linux\nkaede add curated/fmt curated/zlib --registry-dir ./offline-registry\nkaede add util --path ../util\nkaede add --dev doctest\nkaede add --script demo.cpp fmt@^12.2.0",
	},
	{
		name: "remove", group: "项目与依赖",
		usage:       "remove <包名>... [选项]\n      kaede remove --script <文件> <包名>... [选项]",
		description: "移除直接依赖并更新工作区锁文件",
		flags:       projectFlags + " package dev script offline fetch quiet json env no-sync-env",
		notes:       "在工作区子目录运行时自动识别当前成员包。传入 --script 时移除源码顶部 // /// cpx 中的依赖。",
		examples:    "kaede remove fmt zlib\nkaede remove fmt -p app --dev\nkaede remove --script demo.cpp fmt",
	},
	{
		name: "lock", group: "项目与依赖",
		usage:       "lock [选项]",
		description: "生成、检查或升级工作区通用锁文件 kaede.lock",
		flags:       "project cache-dir registry-dir check dry-run locked frozen offline fetch upgrade upgrade-package quiet json env no-sync-env",
		notes:       "--check（或 --locked）仅校验锁文件是否最新而不改写磁盘；--frozen 跳过刷新检查。\n-U/--upgrade 升级全部依赖，-P/--upgrade-package <包名> 可重复指定定向升级的包。",
		examples:    "kaede lock\nkaede lock --check\nkaede lock --dry-run --offline --json\nkaede lock -P fmt\nkaede lock --upgrade\nkaede lock --locked --fetch",
	},
	{
		name: "fetch", group: "项目与依赖", usage: "fetch [选项]",
		description: "按现有锁文件准备依赖输入，不编译或改写工程",
		flags:       projectFlags + matrixFlags + " locked frozen offline all-targets profile release prebuilt workspace-package env-name quiet json",
		notes:       "默认校验清单与锁的一致性。--all-targets 准备整份锁中的目标和特性组合。--offline 只用本地材料。",
		examples:    "kaede fetch --locked\nkaede fetch --all-targets --locked\nkaede fetch --offline --registry-dir ../deps.zip",
	},
	{
		name: "sync", group: "项目与依赖",
		usage:       "sync [目标] [选项]",
		description: "同步依赖构建产物并更新 IDE 编译数据库（compile_commands.json）",
		flags:       buildFlags + " compiler no-ide ide-only json no-sync-env",
		notes:       "默认准备全部适用目标的依赖并同步 .kaede/ide/compile_commands.json 与 debug-maps.json。\n使用 --ide-only 仅刷新编译数据库，使用 --no-ide 仅构建依赖。",
		examples:    "kaede sync\nkaede sync --locked\nkaede sync --ide-only\nkaede sync 'app/*' --release",
	},
	{
		name: "run", group: "构建与运行",
		usage:       "run [目标|脚本文件] [选项] [-- 参数...]\n      kaede run <应用.wasm> [选项] [-- 参数...]",
		description: "构建并运行工程目标，或直接运行 C/C++ 文件和 WASI 应用",
		flags:       buildFlags + " compiler with script edition no-ide cmake cmake-define timeout engine max-threads allow-dir allow-write-dir allow-manage-dir allow-env",
		notes:       "工程入口由 kaede.toml 的 project.build-system 决定，可用 --cmake 临时切换到原生 CMake 读取。\n热缓存命中且无编译动作时静默启动程序。传入 .cpp/.c 等源文件（或 --script）进入单文件脚本模式，支持 -w/--with 临时依赖。",
		examples:    "kaede run\nkaede run app -- --help\nkaede run hello.cpp\nkaede run --with fmt hello.cpp -- arg1\nkaede run --env-name portable\nkaede run ./demo.wasm -- arg1",
	},
	{
		name: "test", group: "构建与运行",
		usage:       "test [目标] [选项] [-- 参数...]",
		description: "构建并运行选中的测试目标，按目标汇总结果",
		flags:       buildFlags + " compiler fail-fast no-run timeout engine max-threads no-ide json allow-dir allow-write-dir allow-manage-dir allow-env",
		notes:       "在多包工作区可用 '包名/*' 选择该成员的所有测试目标。",
		examples:    "kaede test\nkaede test app-test --locked\nkaede test --jobs 4 --timeout 30s --json",
	},
	{
		name: "build", group: "构建与运行",
		usage:       "build [目标] [选项]",
		description: "构建项目目标，可选生成独立应用分发目录",
		flags:       buildFlags + " compiler bundle sbom no-ide timings daemon json cmake cmake-define",
		notes:       "构建成功后自动维护 .kaede/ide/compile_commands.json（可用 --no-ide 关闭）。\n在多包工作区可用 '包名/*' 选择该成员的所有适用目标。\n优先按 kaede.toml 的 project.build-system 选择入口。没有清单时读取支持的 CMakeLists.txt，--cmake 可临时选择原生读取。",
		examples:    "kaede build\nkaede build app --release --bundle --sbom\nkaede build 'app/*' --locked",
	},
	{
		name: "tree", group: "构建与运行",
		usage:       "tree [包名] [选项]",
		description: "显示依赖树、限制深度或反查依赖引入路径",
		flags:       graphFlags + " depth invert json",
		notes:       "省略包名时展开各根目标的依赖树；指定包名时显示其引入路径、版本约束和特性。\n-d/--depth 限制展开层数，--invert 以叶子包或指定包为根反查依赖方。",
		examples:    "kaede tree\nkaede tree --depth 2\nkaede tree --invert\nkaede tree fmt --locked",
	},
	{
		name: "metadata", group: "构建与运行",
		usage:       "metadata --format-version <1|2> [选项]",
		description: "以版本化 JSON 输出工作区、目标、依赖和 SDK 元数据",
		flags:       graphFlags + " format-version prebuilt profile release",
		examples:    "kaede metadata --format-version 1 --locked --offline\nkaede metadata --format-version 2 --env-name ci --frozen",
	},
	{
		name: "export", group: "构建与运行",
		usage:       "export [目标] -o <目录> [选项]\n      kaede export --offline-mirror <目录或ZIP> [选项]",
		description: "导出库 SDK 安装前缀（含可选 CMake 桥接与 SBOM）或离线注册表镜像",
		flags:       buildFlags + " compiler output cmake sbom offline-mirror from-cmake cmake-define generator json",
		notes:       "导出 SDK 使用 -o/--output <目录>；导出当前锁文件的离线镜像使用 --offline-mirror <目录或ZIP>（两者互斥）。",
		examples:    "kaede export -o ../sdk\nkaede export lib -o ../sdk --cmake --sbom --locked\nkaede export lib -o ../sdk --from-cmake -DBUILD_TESTING=OFF\nkaede export --offline-mirror ../hello-offline.zip",
	},
	{
		name: "explain", group: "构建与运行",
		usage:       "explain <包或目标> [选项]",
		description: "查看指定包或目标的动作缓存命中和重编译原因",
		flags:       "project cache-dir target profile release env-name json",
		notes:       "可按 --target、--profile 或 --release 筛选本地缓存诊断记录。",
		examples:    "kaede explain app\nkaede explain fmt --release",
	},
	{
		name: "clean", group: "构建与运行",
		usage:       "clean [选项]",
		description: "清理当前工程构建视图、工作目录、IDE 输出或分发目录",
		flags:       "project dist env env-name quiet",
		notes:       "默认清理 .kaede/ 下的构建视图、工作目录与 IDE 数据；--dist 仅清理 .kaede/dist/ 应用分发目录。\n全局共享缓存请使用 kaede cache prune 或 kaede cache clean 管理。",
		examples:    "kaede clean\nkaede clean --dist",
	},
	{
		name: "package", group: "注册表与缓存", usage: "package [-o 目录] [选项]",
		description: "从原生清单制包并在独立消费工程中离线验证",
		flags:       "project package output registry-dir registry-name sign-key quiet json",
		examples:    "kaede package -o ../release --registry-dir ../dependencies",
	},
	{
		name: "publish", group: "注册表与缓存", usage: "publish --registry-dir 目录 [--dry-run] [选项]",
		description: "验证原生库后将它写入静态稀疏注册表",
		flags:       "project package registry-dir registry-name sign-key dry-run quiet json",
		examples:    "kaede publish --dry-run --registry-dir ../site\nkaede publish --registry-dir ../site --sign-key ../publisher.pem",
	},
	{
		name: "search", group: "注册表与缓存", usage: "search [包名片段] [选项]",
		description: "按包名和目标查询索引摘要，同一包的修订在同一页显示",
		flags:       "project cache-dir registry-dir registry-name target page limit offline quiet json",
		examples:    "kaede search fmt\nkaede search --target wasm32-wasip1 --limit 10 --page 1\nkaede search --offline --registry-dir ./mirror",
	},
	{
		name: "info", group: "注册表与缓存", usage: "info <[注册表/]包名> [选项]",
		description: "查询包的版本、特性、支持条件和已发布 ABI 产物",
		flags:       "project cache-dir registry-dir offline quiet json",
		examples:    "kaede info fmt\nkaede info curated/fmt --json --offline",
	},
	{
		name: "registry", group: "注册表与缓存",
		usage:       "registry <list|verify|publish|pack|migrate|yank> [选项]",
		description: "查询与校验注册表，写入旧版离线镜像或生成静态稀疏注册表",
		examples:    "kaede registry list fmt\nkaede registry verify --registry-dir ./mirror\nkaede registry publish local --recipe ./recipe --source ./source --registry-dir ./mirror\nkaede registry pack ./recipe --source ./upstream.tar.gz --registry-dir ./site",
		subcommands: []command{
			{
				name: "list", usage: "registry list [[注册表/]包名] [选项]",
				description: "查询本地或在线注册表中的包、版本、修订、特性和支持平台",
				flags:       "project cache-dir registry-dir locked frozen offline fetch quiet json",
				notes:       "支持在工程外直接配合 --registry-dir 查询；--offline 或 --frozen 仅查本地目录与缓存。",
				examples:    "kaede registry list\nkaede registry list curated/fmt --registry-dir ./offline-registry.zip",
			},
			{
				name: "yank", usage: "registry yank <包名@版本#修订> --registry-dir <目录> [选项]",
				description: "预览撤回或恢复本地稀疏源的一项修订，按预览摘要写入",
				flags:       "registry-dir registry-name sign-key undo apply quiet json",
				notes:       "普通撤回排除新求解，保留旧锁和历史对象。已签名目录需要对应的签名密钥。",
				examples:    "kaede registry yank 'fmt@12.2.0#6' --registry-dir ./site --json\nkaede registry yank 'fmt@12.2.0#6' --registry-dir ./site --apply <SHA256>",
			},
			{
				name: "migrate", usage: "registry migrate [选项]",
				description: "预览注册表迁移，用预览摘要确认后统一更新成员清单和锁",
				flags:       "project cache-dir registry-dir from to apply offline quiet json",
				notes:       "默认从 curated 迁往 cpx。预览可填充缓存。确认时需沿用相同的源和选项。",
				examples:    "kaede registry migrate --offline --json\nkaede registry migrate --offline --apply <SHA256>",
			},
			{
				name: "verify", usage: "registry verify [选项]",
				description: "使用临时空缓存校验本地注册表目录或离线 ZIP 的全部快照与对象",
				flags:       "registry-dir quiet json",
				notes:       "需要通过 --registry-dir 或 KAEDE_REGISTRY_DIR 指定注册表路径。",
				examples:    "kaede registry verify --registry-dir ./mirror",
			},
			{
				name: "publish", usage: "registry publish <注册表> --recipe <目录> --source <路径> [选项]",
				description: "将配方和源码写入旧版离线镜像",
				flags:       "registry-dir recipe source quiet json",
				notes:       "旧版离线镜像兼容命令。原料和配方校验通过后才更新当前索引，保留历史快照。使用 registry pack 生成静态稀疏注册表。",
				examples:    "kaede registry publish local --recipe ./recipe --source ./source --registry-dir ./mirror",
			},
			{
				name: "pack", usage: "registry pack <配方目录> [选项]",
				description: "校验配方、源码或预编译产物，生成静态稀疏注册表并支持 Ed25519 签名",
				flags:       "source registry-dir registry-name artifacts-dir sign-key quiet json",
				notes:       "用 --registry-dir 或 KAEDE_REGISTRY_DIR 指定输出目录，可选 --sign-key <PEM> 签名。",
				examples:    "kaede registry pack ./recipe --source ./upstream.tar.gz --registry-dir ./site\nkaede registry pack ./recipe --artifacts-dir ./artifacts --registry-dir ./site --sign-key ./key.pem",
			},
		},
	},
	{
		name: "cache", group: "注册表与缓存",
		usage:       "cache <dir|variants|prune|clean> [选项]",
		description: "查看、回收或清空全局本地缓存",
		examples:    "kaede cache dir\nkaede cache prune --dry-run --max-age 30d\nkaede cache clean --dry-run",
		subcommands: []command{
			{
				name: "dir", usage: "cache dir [--cache-dir <DIR>]",
				description: "打印当前生效的全局缓存目录路径",
				flags:       "cache-dir",
				examples:    "kaede cache dir",
			},
			{
				name: "variants", usage: "cache variants [选项]",
				description: "列出按构建身份保存的组件变体，--verify 复核关联对象",
				flags:       "cache-dir verify json",
				examples:    "kaede cache variants --verify --json",
			},
			{
				name: "prune", usage: "cache prune [选项]",
				description: "按保留时限回收过期的动作缓存、注册表对象和历史工具链",
				flags:       "project cache-dir dry-run max-age quiet",
				notes:       "存在其他活动 cpx 进程时跳过本次回收，不会中断正在运行的构建。",
				examples:    "kaede cache prune --dry-run --max-age 30d\nkaede cache prune --max-age 7d",
			},
			{
				name: "clean", usage: "cache clean [选项]",
				description: "清空指定或默认的本地缓存目录",
				flags:       "cache-dir dry-run quiet",
				notes:       "保留缓存根目录本身；活动命令占用缓存时返回 WORKSPACE_BUSY。",
				examples:    "kaede cache clean --dry-run --cache-dir ./kaede-cache\nkaede cache clean --cache-dir ./kaede-cache",
			},
		},
	},
	{
		name: "venv", group: "虚拟环境", usage: "venv [路径] [选项]",
		description: "创建或刷新项目、命名或独立 C/C++ 环境",
		flags:       buildFlags + " name no-dev include-self layout isolation prompt clear json",
		examples:    "kaede venv\nkaede venv --name ci\nkaede venv --layout isolated\nkaede venv ./lab",
	},
	{
		name: "env", group: "虚拟环境", usage: "env <use|info|list|check|repair|hook> [选项]",
		description: "查看、修复或激活环境",
		examples:    "kaede env info\nkaede env list\nkaede env repair --verify",
		subcommands: []command{
			{name: "use", usage: "env use <名称> [选项]", description: "设置本机交互终端的工作区默认环境", flags: "project json"},
			{name: "info", usage: "env info [选项]", description: "显示环境、依赖和工具链状态", flags: "env env-name project json"},
			{name: "list", usage: "env list [选项]", description: "列出缓存中登记的环境", flags: "cache-dir json"},
			{name: "check", usage: "env check [选项]", description: "离线验证锁、依赖、环境和工具链，不编译或更新环境", flags: "env env-name project cache-dir registry-dir offline allow-native-tools quiet json"},
			{name: "repair", usage: "env repair [选项]", description: "从已登记的配置重建环境", flags: "env env-name project cache-dir registry-dir offline verify upgrade-toolchain quiet json"},
			{name: "hook", usage: "env hook <bash|zsh|fish|powershell|cmd> [选项]", description: "输出当前 Shell 的激活脚本", flags: "env env-name project"},
		},
	},
	{
		name: "shell", group: "虚拟环境", usage: "shell [--env DIR | --env-name NAME]",
		description: "用虚拟环境启动一个子 Shell", flags: "env env-name project",
		examples: "kaede shell\nkaede shell --env ./lab",
	},
	{
		name: "exec", group: "虚拟环境", usage: "exec [--env DIR | --env-name NAME | --with PKG...] -- <命令> [参数 ...]",
		description: "在已创建或临时依赖环境中执行命令",
		flags:       buildFlags + " env with no-dev layout isolation",
		examples:    "kaede exec -- cmake -S . -B build -G Ninja\nkaede exec --with curated/fmt -- pkg-config --libs fmt",
	},
	{
		name: "compiler", group: "工具", usage: "compiler <list|bind|info|unbind|configure|check|prepare|repair|pin|unpin> [选项]",
		description: "搜索和绑定本机 C/C++ 编译器，检查工具链并配置工程",
		examples:    "kaede compiler list\nkaede compiler bind\nkaede compiler configure\nkaede compiler unbind",
		subcommands: []command{
			{name: "list", usage: "compiler list [选项]", description: "列出本机 C/C++ 编译器组合，不运行候选编译器", flags: "project target json"},
			{name: "info", usage: "compiler info [选项]", description: "查看当前工程的绑定、版本、路径与安装状态，不安装或执行编译器", flags: "project target cache-dir env-name json"},
			{name: "check", usage: "compiler check [选项]", description: "重新执行 C 和 C++ 编译、归档与链接检查", flags: compilerFlags},
			{name: "prepare", usage: "compiler prepare [选项]", description: "安装并校验工具链，预热当前配置的编译与链接检查", flags: compilerFlags + " fetch source"},
			{name: "repair", usage: "compiler repair [选项]", description: "从验证过的发行包恢复工具链并重新自检，本机安装只检查不改写", flags: compilerFlags + " fetch source"},
			{name: "pin", usage: "compiler pin [选项]", description: "自检后把当前主机与目标的工具链版本和摘要写入 kaede-toolchain.toml", flags: compilerFlags,
				notes: "只记录版本约束，不会在其他机器上安装程序或修改本机绑定。再次执行可更新当前组合。"},
			{name: "unpin", usage: "compiler unpin [选项]", description: "解除当前主机与目标的工具链版本限制，保留本机绑定", flags: "project target env-name quiet json"},
			{name: "bind", usage: "compiler bind [auto|类型|编号|编译器绝对路径] [选项]", description: "搜索并试编译，成功后为本机当前工程保存绑定", flags: "project target cache-dir quiet json",
				notes: "默认按搜索顺序尝试兼容组合，可用 compiler list 查看编号。类型包括 gcc、clang、clang-msvc 和 msvc。\n绑定保存在当前用户配置目录。请只选择可信的本机安装。", examples: "kaede compiler bind\nkaede compiler bind gcc\nkaede compiler bind msvc"},
			{name: "unbind", usage: "compiler unbind [选项]", description: "解除当前工程的本机编译器绑定，恢复默认选择", flags: "project json"},
			{
				name: "configure", usage: "compiler configure [选项]",
				description: "验证 C/C++ 编译和链接，自动配置 cpx、CMake 或独立环境",
				flags:       buildFlags + " compiler mode generator cmake-define json",
				notes: "优先按 kaede.toml 的 project.build-system 选择入口。没有清单时读取支持的 CMakeLists.txt，其他目录会获得独立环境。\n" +
					"用 --mode 临时覆盖。显式 --mode cmake-external 可调用已安装的 CMake，离线或冻结调用只生成工具链环境。",
				examples: "kaede compiler configure\nkaede compiler configure --release --json\nkaede compiler configure --mode cpx",
			},
		},
	},
	{
		name: "daemon", group: "工具", usage: "daemon <start|status|stop|serve> [选项]",
		description: "管理当前用户的本机常驻构建服务",
		notes:       "服务按版本系列和本地缓存目录隔离。只有 kaede build --daemon 会使用服务。更换编译环境或发行文件后请重启服务。",
		examples:    "kaede daemon start\nkaede build --daemon --timings\nkaede daemon status\nkaede daemon stop",
		subcommands: []command{
			{name: "start", usage: "daemon start [选项]", description: "在后台启动本地服务", flags: "cache-dir json"},
			{name: "status", usage: "daemon status [选项]", description: "显示进程与预处理缓存的复用情况", flags: "cache-dir json"},
			{name: "stop", usage: "daemon stop [选项]", description: "停止接收请求，在已接收的构建完成后退出", flags: "cache-dir json"},
			{name: "serve", usage: "daemon serve [选项]", description: "在前台运行本地服务", flags: "cache-dir"},
		},
	},
	{
		name: "version", group: "工具",
		usage:       "version [选项]",
		description: "显示 cpx 版本号和主机目标三元组",
		flags:       "json",
		examples:    "kaede version\nkaede --version",
	},
	{
		name: "help", group: "工具",
		usage:       "help [命令 [子命令]]",
		description: "显示全局帮助或指定命令的详细帮助",
		examples:    "kaede help\nkaede help run\nkaede help cache prune",
	},
	{
		name: "generate-shell-completion", group: "工具",
		usage:       "generate-shell-completion <powershell|bash|zsh|fish>",
		description: "生成指定 Shell 的自动补全脚本",
		examples:    "kaede generate-shell-completion powershell | Out-String | Invoke-Expression\nkaede generate-shell-completion bash > ~/.local/share/bash-completion/completions/kaede",
	},
}

// options 保存一条命令的解析结果及执行期间选定的资源。values 保留原始选项值，
// 重复项与需要校验的数值另存为专用字段。
// positional 属于 cpx，forward 原样传给子进程。
type options struct {
	repairSnapshot   bool
	probeProfile     *model.Profile
	compilerRoot     string           // 单文件脚本所在目录，用于查找编译器绑定。
	checkedCompiler  *toolchain.Tools // 借用已打开的工具链，生命周期由打开它的命令管理。
	compilerProbed   bool             // 本次调用已通过所选 C 与 C++ 驱动的自检。
	grants           wasirun.Grants
	selection        *environmentSelection
	values           map[string]string
	features         []string
	conditions       map[string]string
	when             map[string]string
	with             []string
	upgradePackages  []string
	positional       []string
	forward          []string
	jobs             int
	depth            int
	hasDepth         bool
	timeout          time.Duration
	maxThreads       int
	help             bool
	helpLong         bool
	structured       bool
	color            string
	releaseScript    func() error
	cmakeDefinitions map[string]string
	cmakeGraphs      []model.Graph
}

// Invocation 将全局诊断格式、结果格式和色彩设置与子命令参数分开。JSON 控制错误输出，
// ResultJSON 表示请求结构化结果。
type Invocation struct {
	Args       []string
	JSON       bool
	ResultJSON bool
	Color      string
	Executable string
}

// ParseInvocation 提取全局参数，保留命令及其余参数的相对顺序。即便遇到用法错误，
// 也返回已识别的输出设置供入口报告错误。
func ParseInvocation(args []string) (Invocation, error) {
	inv := Invocation{Args: make([]string, 0, len(args)), Color: "auto"}
	var problem error
	seenDiag := false
	seenColor := false
	jsonResult := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			// 终止符后的 --color 或 --json 等选项属于子程序，连同分隔符一起留给命令解析器。
			inv.Args = append(inv.Args, args[i:]...)
			break
		}
		key, value, assigned := strings.Cut(a, "=")
		switch key {
		case "--diagnostic-format":
			if !assigned && i+1 < len(args) && args[i+1] == "json" {
				i++
				value = args[i]
			}
			if value != "json" {
				problem = usageError("--diagnostic-format 需要参数 json")
			} else {
				inv.JSON = true
			}
			if seenDiag {
				problem = usageError("选项 --diagnostic-format 重复")
			}
			seenDiag = true
		case "--color":
			if !assigned {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					problem = usageError("--color 需要参数 auto、always 或 never")
					seenColor = true
					continue
				}
				i++
				value = args[i]
			}
			switch value {
			case "auto", "always", "never":
				inv.Color = value
			default:
				problem = usageError("--color 仅接受 auto、always 或 never，收到 %q", value)
			}
			if seenColor {
				problem = usageError("选项 --color 重复")
			}
			seenColor = true
		default:
			jsonResult = jsonResult || a == "--json"
			inv.Args = append(inv.Args, a)
		}
	}
	// 结果格式仍由具体命令验证。任一输出通道要求 JSON 时，强制关闭终端颜色控制序列。
	inv.ResultJSON = jsonResult
	if inv.JSON || jsonResult {
		inv.Color = "never"
	}
	return inv, problem
}

// shortOptionKey 只在当前命令可用的选项中查找短名称，其他命令占用同一字母时不会互相干扰。
func shortOptionKey(cmd command, short byte) string {
	for key := range strings.FieldsSeq(cmd.flags) {
		if optionSpecs[key].short == short {
			return key
		}
	}
	return ""
}

// shortOption 将短选项及其紧邻的值规范化为长选项。无值开关后若仍有字符则保留原文，
// 交给解析器报告错误。
func shortOption(cmd command, arg string) string {
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return arg
	}
	key := shortOptionKey(cmd, arg[1])
	if key == "" {
		return arg
	}
	if len(arg) > 2 {
		if optionSpecs[key].value == "" {
			return arg
		}
		return "--" + key + "=" + strings.TrimPrefix(arg[2:], "=")
	}
	return "--" + key
}

// usageError 给参数错误添加统一的 USAGE 诊断码，供进程入口映射退出状态。
func usageError(format string, args ...any) error {
	return fmt.Errorf("USAGE: "+format, args...)
}

// repeatableOption 列出允许出现多次的选项。后续解析按各自规则累积列表、授权或键值对。
func repeatableOption(key string) bool {
	return key == "allow-env" || key == "allow-dir" || key == "allow-write-dir" || key == "allow-manage-dir" || key == "condition" || key == "when" || key == "with" || key == "upgrade-package" || key == "cmake-define"
}

// parse 对照当前命令的选项表解析参数。先逐个检查类型和重复项，
// 再处理别名、跨选项冲突和矩阵条件。
func parse(cmd command, args []string) (options, error) {
	o := options{values: make(map[string]string), color: "auto"}
	allowed := strings.Fields(cmd.flags)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if cmd.name != "run" && cmd.name != "test" && cmd.name != "exec" {
				return o, usageError("%s 不接受程序参数", cmd.name)
			}
			// 子程序参数不再展开短选项或检查取值，原样保留其顺序和内容。
			o.forward = args[i+1:]
			break
		}
		if a == "--help" {
			o.help = true
			o.helpLong = true
			continue
		}
		if a == "-h" {
			o.help = true
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			o.positional = append(o.positional, a)
			continue
		}
		a = shortOption(cmd, a)
		if !strings.HasPrefix(a, "--") {
			return o, withHint(usageError("未知选项 %s", a), fmt.Sprintf("运行 `kaede %s --help` 查看可用选项", cmd.name))
		}
		k, v, assigned := strings.Cut(a[2:], "=")
		if !slices.Contains(allowed, k) {
			if (k == "frozen" || k == "locked") && (cmd.name == "add" || cmd.name == "remove") {
				return o, withHint(
					usageError("%s 不支持选项 --%s", cmd.name, k),
					"编辑依赖需要更新锁文件；若需按现有锁补齐缓存，请运行 `kaede lock --locked --fetch`",
				)
			}
			return o, withHint(usageError("%s 不支持选项 --%s", cmd.name, k), suggestFlag(cmd.name, k, allowed))
		}
		if _, exists := o.values[k]; exists && !repeatableOption(k) {
			return o, usageError("选项 --%s 重复", k)
		}
		takesValue := optionTakesValue(cmd, k)
		if !takesValue {
			if assigned {
				return o, usageError("--%s 是无值开关", k)
			}
			v = "true"
		} else {
			// 分离式取值不能吞掉后续选项。需要传入以连字符开头的值时可以使用等号赋值形式。
			if !assigned {
				i++
				if i == len(args) || strings.HasPrefix(args[i], "-") {
					return o, usageError("--%s 需要参数", k)
				}
				v = args[i]
			}
			if v == "" {
				return o, usageError("--%s 需要非空参数", k)
			}
		}
		switch k {
		case "engine":
			if !wasirun.Engine(v).Valid() {
				return o, usageError("--engine 仅接受 auto、interpreter 或 compiler")
			}
		case "max-threads":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > wasirun.MaxThreads {
				return o, usageError("--max-threads 必须是 1 至 %d 的整数，含主线程", wasirun.MaxThreads)
			}
			o.maxThreads = n
		case "timeout":
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				return o, usageError("--timeout 需要正时长，例如 30s 或 5m")
			}
			o.timeout = d
		case "workspace-package", "registry-name":
			if !model.ValidName(v) {
				return o, usageError("--%s 需要有效的包名", k)
			}
		case "upgrade-package":
			if !model.ValidName(v) {
				return o, usageError("--%s 需要有效的包名", k)
			}
			if !slices.Contains(o.upgradePackages, v) {
				o.upgradePackages = append(o.upgradePackages, v)
			}
		case "allow-dir":
			o.grants.Read = append(o.grants.Read, v)
		case "allow-write-dir":
			o.grants.Write = append(o.grants.Write, v)
		case "allow-manage-dir":
			o.grants.Manage = append(o.grants.Manage, v)
		case "allow-env":
			o.grants.Env = append(o.grants.Env, v)
		case "with":
			if strings.TrimSpace(v) == "" {
				return o, usageError("--with 需要非空依赖声明")
			}
			o.with = append(o.with, v)
		case "depth":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return o, usageError("--depth 需要非负整数，收到 %q", v)
			}
			// 显式深度零表示只展示根层，必须和未设置深度时的默认遍历区分开。
			o.depth = n
			o.hasDepth = true
		case "jobs":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return o, usageError("--jobs 需要正整数，收到 %q", v)
			}
			o.jobs = n
		case "layout":
			if v != "flat" && v != "isolated" {
				return o, usageError("--layout 仅接受 flat 或 isolated")
			}
		case "isolation":
			if v != "strict" && v != "inherit" {
				return o, usageError("--isolation 仅接受 strict 或 inherit")
			}
		case "features":
			for _, item := range strings.Split(v, ",") {
				f := strings.TrimSpace(item)
				if !model.ValidName(f) || slices.Contains(o.features, f) {
					return o, usageError("无效或重复的特性名 %q", f)
				}
				o.features = append(o.features, f)
			}
		case "condition", "when":
			key, value, ok := strings.Cut(v, "=")
			if !ok || key == "" || value == "" {
				return o, usageError("--%s 需要一个清单可声明的 键=值，收到 %q", k, v)
			}
			// --condition 选择本次解析的矩阵组合，--when 写入依赖声明。两者分别检查键的唯一性。
			conditions := &o.conditions
			if k == "when" {
				conditions = &o.when
			}
			if *conditions == nil {
				*conditions = make(map[string]string)
			}
			if _, exists := (*conditions)[key]; exists {
				return o, usageError("条件 %q 重复", key)
			}
			(*conditions)[key] = value
		case "cmake-define":
			key, value, ok := strings.Cut(v, "=")
			if !ok || key == "" {
				return o, usageError("-D 需要 CMake 变量赋值 KEY=VALUE")
			}
			if o.cmakeDefinitions == nil {
				o.cmakeDefinitions = make(map[string]string)
			}
			o.cmakeDefinitions[key] = value
		}
		if k == "prebuilt" && v != "auto" && v != "only" && v != "never" {
			return o, usageError("--prebuilt 需要 auto、only 或 never")
		}
		o.values[k] = v
	}
	// 请求帮助时仍检查单个选项的语法，跳过只有实际执行才需要的组合约束。
	if o.help {
		return o, nil
	}
	if alias := o.values["name"]; alias != "" {
		if o.values["env-name"] != "" {
			return o, usageError("--name 和 --env-name 只能选择一个")
		}
		o.values["env-name"] = alias
	}
	if name := o.values["env-name"]; name != "" {
		if !model.ValidEnvironmentName(name) {
			return o, usageError("无效的环境名称 %q", name)
		}
		// clean 的 --env 是清理范围开关，其他命令的 --env 则显式指定路径，
		// 两者与命名环境的兼容规则不同。
		if o.values["env"] != "" && cmd.name != "clean" || cmd.name == "clean" && o.values["env"] == "" ||
			len(o.with) != 0 || o.values["script"] != "" || o.values["all-targets"] != "" || o.values["from-cmake"] != "" ||
			cmd.name == "venv" && len(o.positional) != 0 || cmd.name == "run" && len(o.positional) > 0 && isScriptPath(o.positional[0]) {
			return o, usageError("--env-name 只能单独选择工作区环境，清理时请用 clean --env --env-name <名称>")
		}
	}
	if o.values["env"] != "" && (o.values["dist"] != "" || o.values["project"] != "" && cmd.name != "clean" || len(o.with) != 0) {
		return o, usageError("--env 与此命令的其他环境或目录选择互斥")
	}
	if cmd.name == "exec" && len(o.with) != 0 && o.values["workspace-package"] != "" {
		return o, usageError("exec --with 创建独立的临时环境，无法用 --workspace-package 选择工作区成员")
	}
	if o.values["quiet"] != "" && o.values["verbose"] != "" {
		return o, usageError("--quiet 和 --verbose 只能选择一个")
	}
	if o.values["locked"] != "" && o.values["frozen"] != "" {
		return o, usageError("--locked 和 --frozen 不能同时使用")
	}
	if o.values["offline"] != "" && o.values["fetch"] != "" {
		return o, usageError("--offline 和 --fetch 不能同时使用")
	}
	if o.values["no-ide"] != "" && o.values["ide-only"] != "" {
		return o, usageError("--no-ide 和 --ide-only 不能同时使用")
	}
	if o.values["no-run"] != "" && (o.vmOptions() || o.values["fail-fast"] != "" || len(o.forward) > 0) {
		return o, usageError("--no-run 只构建测试目标，不能同时指定运行参数、资源限制或 --fail-fast")
	}
	if o.values["release"] != "" {
		if o.values["profile"] != "" {
			return o, usageError("--release 和 --profile 只能选择一个")
		}
		o.values["profile"] = "release"
	}
	if err := model.ValidateMatrixConditions(o.conditions); err != nil {
		return o, usageError("矩阵条件无效，%v", err)
	}
	if o.values["frozen"] != "" && o.values["fetch"] != "" {
		return o, usageError("--frozen 与 --fetch 不能同时使用，请用 --locked --fetch 按锁补件")
	}
	return o, nil
}

// lookup 从顶层命令表精确匹配名称，拼写建议由调用方在失败时生成。
func lookup(name string) (command, bool) {
	for _, cmd := range commands {
		if cmd.name == name {
			return cmd, true
		}
	}
	return command{}, false
}

// lookupSubcommand 将名称解析限制在指定父命令下，返回该子命令自己的参数表和帮助内容。
func lookupSubcommand(parent command, name string) (command, bool) {
	for _, sub := range parent.subcommands {
		if sub.name == name {
			return sub, true
		}
	}
	return command{}, false
}
