package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"cpx/internal/model"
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

func registryCommand(ctx context.Context, o options, out, errOut io.Writer) error {
	if o.values["registry"] == "" {
		return usageError("注册表操作需要 --registry")
	}
	verify, publish := o.values["verify"] != "", o.values["publish"]
	maintenance := verify || publish != ""
	if verify && publish != "" {
		return usageError("--verify 和 --publish 只能选择一个")
	}
	if maintenance && (len(o.positional) != 0 || o.values["cache-dir"] != "") {
		return usageError("校验或发布注册表时不接受包名和 --cache-dir")
	}
	allowed := []string{"registry", "registry-dir", "quiet", "json"}
	if maintenance {
		allowed = append(allowed, "verify", "publish", "recipe", "source")
	} else {
		allowed = append(allowed, "project", "cache-dir", "frozen", "fetch", "recipe", "source")
	}
	for _, flag := range slices.Sorted(maps.Keys(o.values)) {
		if !slices.Contains(allowed, flag) {
			return usageError("tree --registry 不接受 --%s", flag)
		}
	}
	if publish == "" && (o.values["recipe"] != "" || o.values["source"] != "") {
		return usageError("--recipe 和 --source 需要 --publish")
	}
	if o.values["frozen"] != "" && o.values["fetch"] != "" {
		return usageError("注册表目录查询没有固定的锁记录。可用 cpx tree --frozen --fetch 按工程锁文件补齐缓存")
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
		config, configErr := registry.LoadConfig(nil)
		if configErr != nil {
			return configErr
		}
		report, err = registry.VerifyMirrorWithConfig(ctx, mirror, config)
	} else {
		report, err = queryRegistry(ctx, o, errOut)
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

func queryRegistry(ctx context.Context, o options, errOut io.Writer) (_ registry.Catalog, resultErr error) {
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
	online := o.values["frozen"] == ""
	store, err := registry.OpenWithConfig(ctx, cache, config.RegistryDir(o.values["registry-dir"]), config,
		registry.FetchPolicy{Refresh: online, Fetch: online}, o.downloadProgress(errOut))
	if err != nil {
		return registry.Catalog{}, err
	}
	selector := ""
	if len(o.positional) != 0 {
		selector = o.positional[0]
	}
	return store.Catalog(ctx, selector)
}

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

func printRegistryCatalog(out io.Writer, report registry.Catalog, verified bool) error {
	if len(report.Registries) == 0 {
		_, err := fmt.Fprintln(out, "没有匹配的注册表包。")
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
