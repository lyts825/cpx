package resolve

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/registry"
)

// prebuiltSelectionKey 以配方实例、变体和目标为键复用已准备的 SDK，
// 避免把同名的主机和目标产物混用。
type prebuiltSelectionKey struct {
	recipe          *registry.Recipe
	variant, target string
}

// preparePrebuilt 将锁中选中的预编译包和本次原生构建可用的 SDK 关联到图节点。
// 保护句柄先在本函数集中保管，全部成功后才移交，任一步失败都要释放。
func (w *workspace) preparePrebuilt(results []resolved, holdSource func(func() error), closure *lockFile, existing bool, patches map[string]appliedPatch, opt Options, selectNative bool) (resultErr error) {
	policy := cmp.Or(opt.Prebuilt, "auto")
	prepared := make(map[prebuiltSelectionKey]*model.PrebuiltPackage)
	var releases []func() error
	var hold func(func() error)
	if holdSource != nil {
		hold = func(release func() error) { releases = append(releases, release) }
		defer func() {
			for _, release := range releases {
				if resultErr == nil {
					holdSource(release)
				} else {
					_ = release()
				}
			}
		}()
	}
	for _, result := range results {
		for _, key := range orderedPackages(result.nodes) {
			c, variant := result.nodes[key], result.state.artifacts[key]
			lockedSource := existing && sourceArchivePinned(closure, c.id)
			if selectNative {
				if policy == "never" && (variant != nil || c.prefix != nil) {
					return &model.PrebuiltMismatch{Component: c.id, Field: "prebuilt policy", Expected: "source", Actual: "prebuilt-only"}
				}
				if variant == nil {
					var err error
					variant, err = w.selectNativePrebuilt(result, key, c, patches, policy, lockedSource, opt)
					if err != nil {
						return err
					}
				}
			}
			if variant == nil {
				continue
			}
			if c.recipe == nil || c.snapshot == nil {
				return fmt.Errorf("LOCK_INVALID: prebuilt SDK %s has no authenticated registry recipe", c.id)
			}
			target := prebuiltTarget(result.job, key)
			identity := prebuiltSelectionKey{c.recipe, variant.VariantID(), target}
			pkg := prepared[identity]
			if pkg == nil {
				var err error
				pkg, err = c.snapshot.MaterializePrebuilt(c.recipe, variant, target, hold)
				if err != nil {
					// 自动模式只在已有源码锁且可选对象缺失时回退到源码。
					// 遇到不可信对象必须保留错误，不能用自动回退隐藏校验失败。
					code := err.Error()
					if policy == "auto" && lockedSource && c.manifest.Build.Driver == "native" &&
						strings.Contains(code, "OFFLINE_OBJECT_MISSING:") && !strings.Contains(code, "ARTIFACT_UNTRUSTED:") {
						continue
					}
					return fmt.Errorf("%s (host=%s target=%s): %s: %w", result.job.domain, result.job.row.Host, target, result.state.paths[key], err)
				}
				prepared[identity] = pkg
			}
			if result.state.prebuilt == nil {
				result.state.prebuilt = make(map[packageKey]*model.PrebuiltPackage)
			}
			result.state.prebuilt[key] = pkg
		}
	}
	return nil
}

// selectNativePrebuilt 为实际可达的原生库按配置、链接方式和运行库选择可选变体，
// 跳过主机工具和纯头文件。
// 没有选择变体且没有错误时由调用方继续准备源码。
func (w *workspace) selectNativePrebuilt(result resolved, key packageKey, c *choice, patches map[string]appliedPatch, policy string, lockedSource bool, opt Options) (*model.PrebuiltArtifact, error) {
	if c.manifest.Build.Driver != "native" || c.snapshot == nil || key.context == "host" {
		return nil, nil
	}
	if len(c.manifest.Artifacts) == 0 && policy != "only" {
		return nil, nil
	}
	if policy == "never" || opt.SourceFallbacks[c.id] {
		return nil, nil
	}
	if !slices.ContainsFunc(c.manifest.Targets, func(t model.Target) bool {
		return result.state.targets[key][t.Name] && model.LibraryTarget(t.Kind) && t.Kind != "header-only"
	}) {
		return nil, nil
	}
	profile, err := model.EffectiveWorkspaceProfile(opt.Profile, w.manifest.Profiles, result.job.root.manifest.Profiles)
	if err != nil {
		return nil, err
	}
	conditions := maps.Clone(result.job.row.Conditions)
	if conditions == nil {
		conditions = make(map[string]string)
	}
	conditions["profile"], conditions["linkage"] = profile.Name, profile.Linkage
	target := prebuiltTarget(result.job, key)
	runtime := profile.CXXRuntime
	if runtime == "auto" {
		runtime = prebuiltRuntime(result, target, profile)
	}
	conditions["cxx-runtime"] = runtime
	// 补丁改变了源码身份，预编译包不能代表修改后的结果。
	// 只有策略允许且旧锁已固定源码时，才能切换到源码构建。
	if patches[c.id].info != nil {
		if policy == "only" || !lockedSource {
			return nil, &model.PrebuiltMismatch{Component: c.id, Field: "source patch", Expected: "unmodified", Actual: "patched"}
		}
		return nil, nil
	}
	variant, err := c.manifest.SelectPrebuiltArtifact(result.job.row.Host, target, conditions, result.state.features[key])
	if err != nil && strings.HasPrefix(err.Error(), "PREBUILT_VARIANT_MISSING:") {
		if policy != "only" && lockedSource {
			return nil, nil
		}
		return nil, &model.PrebuiltMismatch{Component: c.id, Field: "artifact variant", Expected: conditions, Actual: "unavailable"}
	}
	if err != nil {
		return nil, err
	}
	if !c.snapshot.Signed {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: optional prebuilt SDK %s requires a signed registry", c.id)
	}
	return variant, nil
}

// prebuiltRuntime 推断自动模式下的 C++ 运行库链接方式。MSVC 按 CRT 选择，
// 其他目标只考虑实际参与构建且没有独立 C 接口约定的共享库。
func prebuiltRuntime(result resolved, target string, profile model.Profile) string {
	if target == model.MSVCTarget {
		if profile.CRT == "MD" || profile.CRT == "MDd" {
			return "shared"
		}
		return "static"
	}
	for key, selected := range result.nodes {
		if key.context == "host" {
			continue
		}
		if slices.ContainsFunc(selected.manifest.Targets, func(t model.Target) bool {
			return result.state.targets[key][t.Name] && t.CABI == nil &&
				(t.Kind == "sharedlib" || t.Kind == "lib" && profile.Linkage == "shared")
		}) {
			return "shared"
		}
	}
	return "static"
}

// sourceArchivePinned 原生回退必须同时固定归档和展开后目录树的摘要，
// 避免临时引入未经锁定的源码。
func sourceArchivePinned(closure *lockFile, id string) bool {
	if closure == nil {
		return false
	}
	pin := closure.pkg(id)
	return pin != nil && digestValid(pin.ArchiveSHA256) && digestValid(pin.SourceTreeSHA256)
}

// prebuiltTarget 选取 SDK 实际运行的平台。主机侧依赖不能使用交叉构建的目标平台。
func prebuiltTarget(j job, key packageKey) string {
	if key.context == "host" {
		return j.row.Host
	}
	return j.row.Target
}
