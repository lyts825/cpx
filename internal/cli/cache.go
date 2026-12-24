package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"kaede/internal/actioncache"
	"kaede/internal/build"
	"kaede/internal/env"
	"kaede/internal/platform"
	"kaede/internal/registry"
	"kaede/internal/toolchain"
)

// cacheCommand 解析全局缓存子命令，区分路径查询、变体核验、按时间回收与整库清空，
// 按各自的输出约定返回结果。
func cacheCommand(ctx context.Context, parent command, args []string, inv Invocation, out, errOut io.Writer) error {
	if len(args) == 0 {
		commandHelp(out, parent, inv.Color, false)
		return nil
	}
	if args[0] == "-h" || args[0] == "--help" {
		commandHelp(out, parent, inv.Color, args[0] == "--help")
		return nil
	}
	sub, ok := lookupSubcommand(parent, args[0])
	if !ok {
		return withHint(
			usageError("cache 未知子命令 %q", args[0]),
			suggestSubcommand(parent.name, args[0], subcommandNames(parent)),
		)
	}
	o, err := parse(sub, args[1:])
	if err != nil {
		return err
	}
	o.color = inv.Color
	o.structured = inv.JSON
	if o.help {
		commandHelp(out, sub, inv.Color, o.helpLong)
		return nil
	}
	if len(o.positional) != 0 {
		return usageError("用法  kaede %s", sub.usage)
	}
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	switch sub.name {
	case "dir":
		_, err := fmt.Fprintln(out, cache)
		return err
	case "variants":
		items, err := actioncache.Variants(ctx, cache, o.values["verify"] != "")
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		if o.values["json"] != "" {
			return writeJSON(out, items)
		}
		for _, item := range items {
			if _, err := fmt.Fprintf(out, "%s  %s  %s  %s  %d B\n", item.BuildID, item.Component, item.Origin, item.Target, item.Bytes); err != nil {
				return err
			}
		}
		return nil
	case "prune":
		age, err := maxAge(o.values["max-age"])
		if err != nil {
			return err
		}
		return pruneCache(ctx, cache, o, age, out)
	case "clean":
		return purgeCache(ctx, cache, o, out)
	default:
		return usageError("cache 未知子命令 %q", sub.name)
	}
}

// purgeCache 请求平台层清空缓存根目录内的条目。预览只报告数量，
// 缓存正被使用时以工作区忙退出。
func purgeCache(ctx context.Context, cache string, o options, out io.Writer) error {
	dry := o.values["dry-run"] != ""
	count, busy, err := platform.PurgeCache(ctx, cache, dry, registry.RemoveCacheTree)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	if busy {
		return fmt.Errorf("WORKSPACE_BUSY: 缓存 %s 正在使用中，等待活动命令退出后可重新清空", cache)
	}
	if o.values["quiet"] != "" {
		return nil
	}
	action := "已清理"
	if dry {
		action = "预计清理"
	}
	_, err = fmt.Fprintf(out, "%s %s 中的 %d 个顶层缓存项。\n", action, cache, count)
	return err
}

// pruneCache 尝试取得独占回收租约，按引用和保留时长清理各类缓存对象。
// 存在活动使用方时跳过本轮，不打断正在运行的构建。
func pruneCache(ctx context.Context, cache string, o options, age time.Duration, out io.Writer) (resultErr error) {
	dry := o.values["dry-run"] != ""
	start := o.values["project"]
	root, err := projectRoot(start)
	// 未明确指定工程时允许在工程外清理全局缓存，显式给出的无效路径则须先报告错误。
	if err != nil && (start != "" || !errors.Is(err, errNoProject)) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return phase("CACHE_FAILED", err)
	}
	ctx, release, acquired, err := platform.TryCollectCacheContext(ctx, cache)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	if !acquired {
		if o.values["quiet"] == "" {
			_, err := fmt.Fprintln(out, "缓存正在使用中，本次回收已跳过。")
			return err
		}
		return nil
	}
	defer releaseAfter(&resultErr, release)
	cutoff := time.Now().Add(-age)
	environments, err := env.List(ctx, cache, dry)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	// 先汇总已登记环境正在引用的组件变体，再回收动作缓存，防止仍在使用的旧变体因超龄而被删除。
	pinned := map[string]bool{}
	for _, entry := range environments {
		for _, id := range entry.Variants {
			pinned[id] = true
		}
	}
	report, err := actioncache.GCWithVariants(ctx, cache, root, dry, age, pinned)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	if o.values["quiet"] == "" {
		if err := writeResult(out, report, nil); err != nil {
			return err
		}
	}
	// 同一批环境还会固定工具链。仓库对象与工具链各自解释引用关系，
	// 共用本轮的时间界限和预览标志。
	protected := make(map[string]bool, len(environments))
	for _, entry := range environments {
		protected[entry.Toolchain] = true
	}
	pruneTools := func(cache string, cutoff time.Time, dry bool) (string, error) {
		return toolchain.PruneWithProtected(cache, cutoff, dry, protected)
	}
	for _, prune := range []func(string, time.Time, bool) (string, error){registry.Prune, pruneTools} {
		if err := ctx.Err(); err != nil {
			return phase("CACHE_FAILED", err)
		}
		report, err := prune(cache, cutoff, dry)
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		if o.values["quiet"] == "" {
			if err := writeResult(out, report, nil); err != nil {
				return err
			}
		}
	}
	temporary, err := env.PruneEphemeral(cache, cutoff, dry)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	if o.values["quiet"] == "" && (len(protected) != 0 || temporary != 0) {
		if _, err := fmt.Fprintf(out, "虚拟环境引用 %d 个工具链，符合回收条件的临时环境 %d 个。\n", len(protected), temporary); err != nil {
			return err
		}
	}
	// 历史构建视图属于具体工程，只有定位到工作区后才能执行这部分清理。
	if root != "" {
		count, err := build.PruneViews(ctx, root, dry)
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		if o.values["quiet"] == "" {
			verb := "已回收"
			if dry {
				verb = "可回收"
			}
			_, err = fmt.Fprintf(out, "%s %d 个历史构建视图。\n", verb, count)
			return err
		}
	}
	return nil
}
