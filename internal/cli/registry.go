package cli

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"cpx/internal/platform"
	"cpx/internal/registry"
)

func registryMode(o options) bool {
	for _, flag := range []string{"registry", "verify", "publish", "recipe", "source"} {
		if o.values[flag] != "" {
			return true
		}
	}
	return false
}

func registryCommand(ctx context.Context, o options, out io.Writer) (resultErr error) {
	if o.values["registry"] == "" {
		return usageError("注册表操作需要 --registry")
	}
	for _, flag := range slices.Sorted(maps.Keys(o.values)) {
		switch flag {
		case "registry", "registry-dir", "cache-dir", "json", "verify", "publish", "recipe", "source":
		default:
			return usageError("tree --registry 不接受 --%s", flag)
		}
	}
	verify, publish := o.values["verify"] != "", o.values["publish"]
	if verify && publish != "" {
		return usageError("--verify 和 --publish 只能选择一个")
	}
	if (verify || publish != "") && (len(o.positional) != 0 || o.values["cache-dir"] != "") {
		return usageError("校验或发布注册表时不接受包名和 --cache-dir")
	}
	if publish == "" && (o.values["recipe"] != "" || o.values["source"] != "") {
		return usageError("--recipe 和 --source 需要 --publish")
	}
	mirror := o.values["registry-dir"]
	if mirror == "" {
		mirror = os.Getenv("CPX_REGISTRY_DIR")
	}
	if publish != "" {
		result, err := registry.Publish(ctx, mirror, publish, o.values["recipe"], o.values["source"])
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
	}
	var report registry.Catalog
	var err error
	if verify {
		if mirror == "" {
			return usageError("--verify 需要 --registry-dir 或 CPX_REGISTRY_DIR")
		}
		report, err = registry.VerifyMirror(ctx, mirror)
	} else {
		cache, err := cacheDirectory(o.values["cache-dir"])
		if err != nil {
			return err
		}
		ctx, release, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		defer releaseAfter(&resultErr, release)
		store, openErr := registry.Open(cache, mirror)
		if openErr != nil {
			return openErr
		}
		selector := ""
		if len(o.positional) != 0 {
			selector = o.positional[0]
		}
		report, err = store.Catalog(ctx, selector)
		if err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, report)
	}
	return printRegistryCatalog(out, report, verify)
}

func printRegistryCatalog(out io.Writer, report registry.Catalog, verified bool) error {
	if len(report.Registries) == 0 {
		_, err := fmt.Fprintln(out, "没有匹配的离线注册表包。")
		return err
	}
	var result strings.Builder
	for _, available := range report.Registries {
		fmt.Fprintf(&result, "%s  SHA-256 %s\n", available.Name, available.SHA256)
		for _, port := range available.Versions {
			status := ""
			if port.Yanked {
				status = "  已撤回"
			}
			fmt.Fprintf(&result, "  %s@%s#%d%s\n", port.Name, port.Version.Version, port.Revision, status)
			if len(port.Features) > 0 {
				fmt.Fprintf(&result, "    特性 %s\n", strings.Join(port.Features, ", "))
			}
			supports := make([]string, 0, len(port.Supports))
			for _, rule := range port.Supports {
				parts := make([]string, 0, len(rule))
				for _, key := range slices.Sorted(maps.Keys(rule)) {
					parts = append(parts, key+"="+rule[key])
				}
				supports = append(supports, strings.Join(parts, " "))
			}
			if len(supports) == 0 {
				supports = []string{"未限定"}
			}
			fmt.Fprintf(&result, "    支持目标 %s\n", strings.Join(supports, ", "))
		}
		if verified {
			fmt.Fprintf(&result, "  已校验当前快照及 %d 个历史快照\n", len(available.Snapshots))
		}
	}
	_, err := io.WriteString(out, result.String())
	return err
}
