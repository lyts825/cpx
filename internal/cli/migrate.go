package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"

	"kaede/internal/platform"
	"kaede/internal/resolve"
)

// migrateRegistry 在共享缓存租约内生成或应用仓库迁移计划。默认从 curated 迁往 cpx，
// 只有提供匹配的计划摘要时才提交清单与锁的变更。
func migrateRegistry(ctx context.Context, o options, out, errOut io.Writer) (resultErr error) {
	if len(o.positional) > 0 {
		return usageError("用法  kaede registry migrate [选项]")
	}
	root, err := projectRoot(o.values["project"])
	if err != nil {
		return err
	}
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	ctx, release, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	opt, err := o.resolveOptions(ctx, cache)
	if err != nil {
		return err
	}
	opt.Progress = o.downloadProgress(errOut)
	from, to := cmp.Or(o.values["from"], "curated"), cmp.Or(o.values["to"], "cpx")
	report, err := resolve.MigrateRegistry(root, opt, from, to, o.values["apply"])
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, report)
	}
	var b strings.Builder
	state := "迁移预览"
	if report.Applied {
		state = "迁移完成"
	}
	fmt.Fprintf(&b, "%s  %s → %s\n", state, from, to)
	for _, file := range report.Files {
		fmt.Fprintf(&b, "  %s  %s → %s\n", file.Path, file.Before, file.After)
	}
	// 分别展示变更的包身份和依赖边。存在补丁或覆盖层时显示实际生效的源码树，
	// 便于核对迁移后的构建输入。
	packages := func(mark string, items []resolve.MigrationPackage) {
		for _, p := range items {
			fmt.Fprintf(&b, "%s %s\n  配方 %s\n  归档 %s\n  源码 %s\n", mark, p.ID, p.Recipe, p.Archive, cmp.Or(p.EffectiveTree, p.Tree))
		}
	}
	packages("-", report.Removed)
	packages("+", report.Added)
	edges := func(mark string, items []resolve.MigrationEdge) {
		for _, e := range items {
			fmt.Fprintf(&b, "%s %s → %s  %s（%d 个解）\n", mark, e.From, e.To, e.Request, len(e.Domains))
		}
	}
	edges("-", report.RemovedEdges)
	edges("+", report.AddedEdges)
	if report.Applied {
		b.WriteString("已更新清单与锁。使用 kaede env repair --verify 重建受影响的环境。\n")
	} else {
		fmt.Fprintf(&b, "确认后以相同选项再次运行，并追加 --apply %s\n", report.PlanSHA256)
	}
	_, err = io.WriteString(out, b.String())
	return err
}
