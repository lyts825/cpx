package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/registry"
)

// registryCommand 分派仓库查询、校验、迁移、撤回和发布操作。
// 不同子命令对输入与目标目录的要求各不相同，在调用仓库层之前分别检查。
func registryCommand(ctx context.Context, parent command, args []string, inv Invocation, out, errOut io.Writer) error {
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
			usageError("registry 未知子命令 %q", args[0]),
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
	mirror := o.values["registry-dir"]
	if mirror == "" {
		mirror = os.Getenv("KAEDE_REGISTRY_DIR")
	}
	switch sub.name {
	case "yank":
		// 撤回和恢复会改变索引，要求显式指定操作目录。没有 --apply 时仅输出计划及确认所需的摘要。
		if len(o.positional) != 1 || o.values["registry-dir"] == "" {
			return usageError("用法  kaede %s", sub.usage)
		}
		plan, err := registry.Yank(ctx, registry.YankOptions{
			RegistryDir: mirror, RegistryName: o.values["registry-name"], SignKey: o.values["sign-key"],
			Revision: o.positional[0], Undo: o.values["undo"] != "", Apply: o.values["apply"],
		})
		if err != nil {
			return err
		}
		if o.values["json"] != "" {
			return writeJSON(out, plan)
		}
		if o.values["quiet"] != "" {
			return nil
		}
		verb := "撤回"
		if !plan.To {
			verb = "恢复"
		}
		if plan.Applied {
			_, err = fmt.Fprintf(out, "已确认%s %s，索引 SHA-256 %s\n", verb, plan.ID, plan.Index)
		} else {
			_, err = fmt.Fprintf(out, "预览%s %s，撤回标志 %t → %t\n索引 SHA-256 %s → %s\n确认时沿用相同参数并加 --apply %s\n", verb, plan.ID, plan.From, plan.To, plan.Previous, plan.Index, plan.Plan)
		}
		return err
	case "migrate":
		return migrateRegistry(ctx, o, out, errOut)
	case "list":
		if len(o.positional) > 1 {
			return usageError("用法  kaede %s", sub.usage)
		}
		if len(o.positional) == 1 && strings.TrimSpace(o.positional[0]) == "" {
			return usageError("registry list 需要非空包名")
		}
		// 目录查询没有可用于取回某一版本的锁定条目，因而不支持一边要求锁定一边请求联网补件。
		if (o.values["frozen"] != "" || o.values["locked"] != "") && o.values["fetch"] != "" {
			return usageError("注册表目录查询没有固定的锁记录，不能同时使用 --frozen/--locked 和 --fetch")
		}
		report, err := queryRegistry(ctx, sub.name, o, errOut)
		if err != nil {
			return err
		}
		if o.values["json"] != "" {
			return writeJSON(out, report)
		}
		return printRegistryCatalog(out, report, false)
	case "verify":
		if len(o.positional) != 0 {
			return usageError("用法  kaede %s", sub.usage)
		}
		if mirror == "" {
			return usageError("registry verify 需要 --registry-dir 或 KAEDE_REGISTRY_DIR")
		}
		config, configErr := registry.LoadConfig(nil)
		if configErr != nil {
			return configErr
		}
		report, err := registry.VerifyMirrorWithConfig(ctx, mirror, config)
		if err != nil {
			return err
		}
		if o.values["json"] != "" {
			return writeJSON(out, report)
		}
		return printRegistryCatalog(out, report, true)
	case "publish":
		if len(o.positional) != 1 || strings.TrimSpace(o.positional[0]) == "" {
			return usageError("用法  kaede %s", sub.usage)
		}
		if o.values["recipe"] == "" || o.values["source"] == "" {
			return withHint(usageError("registry publish 写入旧版离线镜像，需要 --recipe 和 --source"),
				"用 `kaede registry pack` 生成可签名的静态稀疏注册表")
		}
		if mirror == "" {
			return usageError("registry publish 需要 --registry-dir 或 KAEDE_REGISTRY_DIR")
		}
		// 旧版离线镜像使用配方与源码两个独立输入，返回历史快照和各源码对象的身份，
		// 便于核对发布结果。
		result, err := registry.Publish(ctx, mirror, o.positional[0], o.values["recipe"], o.values["source"])
		if err != nil {
			return err
		}
		if o.values["json"] != "" {
			return writeJSON(out, result)
		}
		_, err = fmt.Fprintf(out, "%s/%s@%s#%d\nsnapshot-sha256 %s\n",
			result.Registry, result.Name, result.Version.Version, result.Revision, result.SnapshotSHA256)
		if err == nil {
			if result.ArchiveSHA256 != "" {
				_, err = fmt.Fprintf(out, "archive-sha256 %s\n", result.ArchiveSHA256)
			} else {
				_, err = fmt.Fprintf(out, "source-kind %s\n", result.SourceKind)
			}
		}
		if err == nil {
			_, err = fmt.Fprintf(out, "tree-sha256 %s\nport-tree-sha256 %s\n", result.SourceTreeSHA256, result.PortTreeSHA256)
		}
		if err == nil && result.PatchedTreeSHA256 != "" {
			_, err = fmt.Fprintf(out, "patched-tree-sha256 %s\n", result.PatchedTreeSHA256)
		}
		return err
	case "pack":
		if len(o.positional) != 1 || strings.TrimSpace(o.positional[0]) == "" {
			return usageError("用法  kaede %s", sub.usage)
		}
		return packPortCommand(ctx, o.positional[0], o, out)
	default:
		return usageError("registry 未知子命令 %q", sub.name)
	}
}

// indexRegistryCommand 处理 search 和 info 的不同查询要求。
// info 在能定位当前工程时补充本地构建留下的预编译兼容性记录。
func indexRegistryCommand(ctx context.Context, cmd command, o options, out, errOut io.Writer) error {
	count := len(o.positional)
	if count > 1 || cmd.name == "info" && count != 1 || count == 1 && strings.TrimSpace(o.positional[0]) == "" {
		return usageError("用法  kaede %s", cmd.usage)
	}
	report, err := queryRegistry(ctx, cmd.name, o, errOut)
	if err != nil {
		return err
	}
	var compatibility []compatibilityRecord
	if cmd.name == "info" {
		if root, err := projectRoot(o.values["project"]); err == nil {
			compatibility = readCompatibility(root, o.positional[0], "", "")
		}
	}
	if o.values["json"] != "" {
		return writeJSON(out, struct {
			registry.Catalog
			Compatibility []compatibilityRecord `json:"compatibility,omitempty"`
		}{report, compatibility})
	}
	if err := printRegistryCatalog(out, report, false); err != nil {
		return err
	}
	return printCompatibility(out, compatibility)
}

// queryRegistry 合并工程清单与用户仓库配置，检查分页范围，
// 并在共享缓存租约内执行搜索、详情或目录查询。
func queryRegistry(ctx context.Context, name string, o options, errOut io.Writer) (_ registry.Catalog, resultErr error) {
	page, limit := 1, 20
	for _, v := range []struct {
		name string
		dest *int
		max  int
	}{{"page", &page, 1000000}, {"limit", &limit, 1000}} {
		if raw := o.values[v.name]; raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > v.max {
				return registry.Catalog{}, usageError("--%s 需要 1 到 %d 之间的整数", v.name, v.max)
			}
			*v.dest = n
		}
	}
	project, err := registryQueryManifest(o.values["project"])
	if err != nil {
		return registry.Catalog{}, err
	}
	config, err := registry.LoadConfig(project)
	if err != nil {
		return registry.Catalog{}, err
	}
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return registry.Catalog{}, err
	}
	ctx, release, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
	if err != nil {
		return registry.Catalog{}, phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	// 查询默认允许刷新和补齐索引，冻结、锁定或离线选项中的任意一项都会将访问限制在本地。
	online := o.values["frozen"] == "" && o.values["locked"] == "" && o.values["offline"] == ""
	store, err := registry.OpenWithConfig(ctx, cache, config.RegistryDir(o.values["registry-dir"]), config,
		registry.FetchPolicy{Refresh: online, Fetch: online}, o.downloadProgress(errOut))
	if err != nil {
		return registry.Catalog{}, err
	}
	selector := ""
	if len(o.positional) != 0 {
		selector = o.positional[0]
	}
	switch name {
	case "search":
		return store.Search(ctx, o.values["registry-name"], selector, o.values["target"], page, limit)
	case "info":
		return store.IndexCatalog(ctx, selector, "")
	}
	return store.Catalog(ctx, selector)
}

// registryQueryManifest 尝试读取工程级仓库声明。没有显式指定工程时允许在工程外查询，
// 工程已存在但读取失败时仍报告原错误。
func registryQueryManifest(requested string) (*model.Manifest, error) {
	root, err := projectRoot(requested)
	if requested == "" && errors.Is(err, errNoProject) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return model.LoadManifest(root)
}

// printRegistryCatalog 输出包版本、修订、目标覆盖和预编译接口信息。
// 没有结果时根据索引状态区分空目录、空页、目标不受支持或缺少覆盖信息。
func printRegistryCatalog(out io.Writer, report registry.Catalog, verified bool) error {
	if len(report.Registries) == 0 {
		message := "没有匹配的注册表包。"
		if p := report.Search; p != nil {
			switch p.Status {
			case "empty":
				message = "注册表目录为空。"
			case "page-empty":
				message = fmt.Sprintf("第 %d 页没有更多结果。", p.Page)
			case "target-unsupported":
				message = fmt.Sprintf("找到匹配的包，但索引中没有支持 %s 的版本。", p.Target)
			case "coverage-unknown":
				message = fmt.Sprintf("匹配的包缺少 %s 目标信息，请用 kaede info 核对配方。", p.Target)
			}
		}
		_, err := fmt.Fprintln(out, message)
		return err
	}
	var result strings.Builder
	for _, available := range report.Registries {
		fmt.Fprint(&result, available.Name)
		if available.Kind != "" {
			fmt.Fprintf(&result, "  %s", available.Kind)
		}
		if available.SHA256 != "" {
			fmt.Fprintf(&result, "  SHA-256 %s", available.SHA256)
		}
		fmt.Fprintln(&result)
		for _, port := range available.Versions {
			status := ""
			if port.Yanked {
				status = "  已撤回"
			}
			fmt.Fprintf(&result, "  %s@%s#%d%s\n", port.Name, port.Version.Version, port.Revision, status)
			if port.Description != "" {
				fmt.Fprintf(&result, "    %s\n", port.Description)
			}
			if port.License != "" {
				fmt.Fprintf(&result, "    许可证 %s\n", port.License)
			}
			if len(port.Features) > 0 {
				fmt.Fprintf(&result, "    特性 %s\n", strings.Join(port.Features, ", "))
			}
			// 未提供支持条件与明确没有限制含义不同。前者不输出这一行，后者显示“未限定”。
			if port.Supports != nil {
				supports := []string{"未限定"}
				if len(port.Supports) != 0 {
					supports = make([]string, len(port.Supports))
					for i, rule := range port.Supports {
						supports[i] = catalogConditions(rule)
					}
				}
				fmt.Fprintf(&result, "    支持目标 %s\n", strings.Join(supports, ", "))
			}
			for _, artifact := range port.Artifacts {
				fmt.Fprintf(&result, "    预编译 %s  ABI %s", catalogConditions(artifact.When), artifact.ABI)
				if artifact.CXXRuntime != "" {
					fmt.Fprintf(&result, "  C++ 运行库 %s", artifact.CXXRuntime)
				}
				fmt.Fprintf(&result, "  收据 %s\n", artifact.ReceiptSHA256)
			}
		}
		if verified {
			fmt.Fprintf(&result, "  已校验当前快照及 %d 个历史快照\n", len(available.Snapshots))
		}
	}
	if p := report.Search; p != nil {
		if p.UnknownCoverage > 0 {
			fmt.Fprintf(&result, "%d 个包未声明目标信息，已跳过。\n", p.UnknownCoverage)
		}
		if p.HasNext {
			fmt.Fprintf(&result, "继续查看请使用 --page %d --limit %d\n", p.Page+1, p.Limit)
		}
	}
	_, err := io.WriteString(out, result.String())
	return err
}

// catalogConditions 将目标条件按键名排序后输出，保证相同的条件集合具有稳定的可读表示。
func catalogConditions(rule map[string]string) string {
	parts := make([]string, 0, len(rule))
	for _, key := range slices.Sorted(maps.Keys(rule)) {
		parts = append(parts, key+"="+rule[key])
	}
	return strings.Join(parts, " ")
}
