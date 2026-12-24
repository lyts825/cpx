package cli

import (
	"errors"
	"fmt"
	"strings"
)

// HintedError 将修复建议与原始错误并列保存。调用方可以分别渲染正文和提示，
// 错误分类仍依据原始原因。
type HintedError struct {
	Err  error
	Hint string
}

// Error 只返回原诊断文本，避免提示内容被重复输出或参与诊断码识别。
func (e *HintedError) Error() string { return e.Err.Error() }

// Unwrap 保留底层错误链，使附加建议后仍可通过 errors.Is 和 errors.As 判断原因。
func (e *HintedError) Unwrap() error { return e.Err }

// withHint 在错误和提示都存在时才添加包装，允许调用方直接传入可能为空的建议。
func withHint(err error, hint string) error {
	if err == nil || hint == "" {
		return err
	}
	return &HintedError{Err: err, Hint: hint}
}

// ExtractHint 优先提取错误链上针对具体操作给出的建议，
// 缺少显式建议时再按诊断码和错误上下文提供处理办法。
func ExtractHint(err error, code string) string {
	var hinted *HintedError
	if errors.As(err, &hinted) && hinted.Hint != "" {
		return hinted.Hint
	}
	switch code {
	case "PREBUILT_INCOMPATIBLE", "PREBUILT_VARIANT_MISSING":
		return "选择与 SDK 匹配的目标和配置，或为已有源码钉扎的配方使用 --prebuilt=never"
	case "ENV_NOT_FOUND":
		return "运行 `kaede venv` 创建环境，或用 --env <目录> 指定已有环境"
	case "ENV_TOOLCHAIN_MISSING", "ENV_CORRUPT":
		return "运行 `kaede env repair --verify` 复核工具链并重建环境"
	case "ENV_BUSY":
		return "关闭使用环境中编译器或 DLL 的进程后重试"
	case "ENV_UNOWNED":
		return "先备份并移出未登记文件，再刷新或清理环境"
	case "ENV_MISMATCH":
		return "使用 --clear 切换绑定，或选择新的环境目录"
	case "ENV_HEADER_CONFLICT":
		return "用 `kaede venv --layout isolated` 保留各包独立的头文件目录"
	case "LOCK_STALE":
		return "运行 `kaede lock` 更新锁文件，或使用 `--frozen` 跳过锁刷新检查"
	case "LOCK_SOLUTION_MISSING":
		if strings.Contains(err.Error(), "environments.") {
			return "在 workspace.resolve-targets 补充对应宿主、目标、特性和条件，然后运行 `kaede lock`"
		}
		return "运行 `kaede lock` 生成或更新当前平台的锁文件"
	case "OFFLINE_OBJECT_MISSING":
		return "联网环境可运行 `kaede sync --fetch` 补齐缺失对象，离线环境请提供 `--registry-dir <路径>`"
	case "WORKSPACE_BUSY":
		return "等待同工作区或缓存的其他 kaede 进程退出后重试"
	case "WORKSPACE_TRANSACTION_PENDING":
		return "运行 `kaede lock` 恢复上次中断的依赖事务"
	case "TOOLCHAIN_MISSING":
		if err != nil && strings.Contains(err.Error(), "KAEDE_WASI_SDK") {
			return "将对应宿主的 WASI SDK 归档放在 kaede 旁，或用 KAEDE_WASI_SDK 指定归档文件"
		}
		return "请使用与当前操作系统和架构匹配的 kaede 发行可执行文件"
	}
	return ""
}

// retiredCommandHint 为已移除的命令与旧缩写指明当前用法，
// 避免把版本迁移问题误判为拼写错误。
func retiredCommandHint(name string) string {
	switch name {
	case "new":
		return "v2 中请使用 `kaede init [目录]` 创建或初始化工程"
	case "why":
		return "请使用 `kaede tree <包名>` 或 `kaede tree --invert` 查看依赖引入路径"
	case "resolve":
		return "请使用 `kaede lock` 生成或更新锁文件"
	case "install":
		return "请使用 `kaede sync` 同步依赖与编译数据库"
	case "gc":
		return "请使用 `kaede cache prune` 回收过期缓存，或 `kaede cache clean` 清空缓存"
	case "abi-explain":
		return "请使用 `kaede explain <包或目标>` 查看缓存命中与重编译原因"
	case "licenses":
		return "请使用 `kaede --licenses` 查看内置组件的第三方许可"
	case "b":
		return "请使用 `kaede build`"
	case "r":
		return "请使用 `kaede run`"
	case "t":
		return "请使用 `kaede test`"
	case "rm":
		return "请使用 `kaede remove`"
	default:
		return ""
	}
}

// retiredFlagHint 结合所属命令解释已迁移的选项，使旧用法能指向对应的新命令或参数。
func retiredFlagHint(cmdName, flag string) string {
	switch {
	case cmdName == "build" && flag == "lock-only":
		return "v2 中请使用 `kaede lock` 管理锁文件"
	case cmdName == "build" && flag == "upgrade":
		return "v2 中请使用 `kaede lock --upgrade` 更新全部依赖"
	case cmdName == "build" && flag == "deps-only":
		return "v2 中请使用 `kaede sync` 同步依赖与编译数据库"
	case cmdName == "build" && flag == "compile-commands":
		return "v2 中请使用 `kaede sync --ide-only`（`kaede sync` 与 `kaede build` 默认自动维护编译数据库）"
	case cmdName == "build" && flag == "export":
		return "v2 中请使用 `kaede export [目标] -o <目录>` 导出库和安装清单"
	case cmdName == "build" && flag == "export-offline":
		return "v2 中请使用 `kaede export --offline-mirror <目录或ZIP>` 导出离线镜像"
	case cmdName == "build" && flag == "explain":
		return "v2 中请使用 `kaede explain <包或目标>` 查看缓存命中原因"
	case cmdName == "build" && flag == "pack-port":
		return "v2 中请使用 `kaede registry pack <配方目录>` 生成静态稀疏注册表"
	case cmdName == "tree" && flag == "registry":
		return "v2 中请使用 `kaede registry list [包名]` 查询注册表"
	case cmdName == "tree" && flag == "verify":
		return "v2 中请使用 `kaede registry verify --registry-dir <路径>` 校验镜像"
	case cmdName == "tree" && flag == "publish":
		return "旧版离线镜像用 `kaede registry publish`，静态稀疏注册表用 `kaede registry pack`"
	case cmdName == "clean" && flag == "cache":
		return "v2 中请使用 `kaede cache prune` 回收过期缓存"
	case cmdName == "clean" && flag == "purge-cache":
		return "v2 中请使用 `kaede cache clean` 清空本地缓存"
	case cmdName == "add" && flag == "update":
		return "v2 中 `kaede add` 默认幂等，直接运行 `kaede add <包名>` 即可更新已有依赖"
	case (cmdName == "lock" || cmdName == "build") && flag == "upgrade-pkg":
		return "请使用 `-P` / `--upgrade-package <包名>` 指定要升级的包"
	case flag == "name" && (cmdName == "build" || cmdName == "run" || cmdName == "test"):
		return "请直接将目标名作为位置参数传入，例如 `kaede " + cmdName + " <目标>`"
	default:
		return ""
	}
}

// suggestCommand 优先给出明确的命令迁移提示，再从顶层命令中查找拼写相近的候选。
func suggestCommand(input string) string {
	if hint := retiredCommandHint(input); hint != "" {
		return hint
	}
	names := make([]string, 0, len(commands))
	for _, cmd := range commands {
		names = append(names, cmd.name)
	}
	if match := closestMatch(input, names, 3); match != "" {
		return fmt.Sprintf("你是不是想运行 `kaede %s`？运行 `kaede --help` 查看全部命令", match)
	}
	return "运行 `kaede --help` 查看全部可用命令"
}

// suggestSubcommand 只在当前父命令范围内推荐子命令。没有足够接近的候选时列出全部有效名称。
func suggestSubcommand(parent, input string, subcommands []string) string {
	if match := closestMatch(input, subcommands, 3); match != "" {
		return fmt.Sprintf("你是不是想运行 `kaede %s %s`？", parent, match)
	}
	return fmt.Sprintf("可用子命令：%s；运行 `kaede %s --help` 查看用法", strings.Join(subcommands, "、"), parent)
}

// suggestFlag 对旧参数给出迁移方式，否则在本命令允许的选项里查找近似拼写。
func suggestFlag(cmdName, flag string, allowed []string) string {
	if hint := retiredFlagHint(cmdName, flag); hint != "" {
		return hint
	}
	if match := closestMatch(flag, allowed, 3); match != "" {
		return fmt.Sprintf("你是不是想用 `--%s`？", match)
	}
	return fmt.Sprintf("运行 `kaede %s --help` 查看可用选项", cmdName)
}

// closestMatch 忽略大小写比较编辑距离。短候选使用更严格的阈值，
// 距离相同时保留声明顺序靠前的项。
func closestMatch(input string, candidates []string, maxDist int) string {
	lower := strings.ToLower(strings.TrimSpace(input))
	if lower == "" {
		return ""
	}
	best := ""
	bestDist := maxDist + 1
	for _, candidate := range candidates {
		d := levenshtein(lower, strings.ToLower(candidate))
		limit := maxDist
		if len(candidate) <= 3 {
			limit = min(limit, 1)
		} else if len(candidate) <= 5 {
			limit = min(limit, 2)
		}
		if d <= limit && d < bestDist {
			bestDist = d
			best = candidate
		}
	}
	return best
}

// levenshtein 按 Unicode 码点计算插入、删除和替换所需的最少次数。
// 每轮只使用上一行和当前行，空间随第二个参数长度增长。
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			curr[j] = min(del, ins, sub)
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}
