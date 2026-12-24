package resolve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/registry"
)

// ExportOffline 按现有锁导出全部求解任务需要的注册表材料。
// 持有缓存和工作区的共享锁，校验现有选择，不生成或写入新解。
func ExportOffline(root, destination string, opt Options) (_ string, resultErr error) {
	root, err := cleanPath(".", root)
	if err != nil {
		return "", err
	}
	cache, err := registryCacheDir(opt)
	if err != nil {
		return "", err
	}
	ctx := opt.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, releaseCache, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, releaseCache()) }()

	releaseWorkspace, err := lockWorkspace(root, true)
	if err != nil {
		return "", err
	}
	defer releaseWorkspace()
	if err := checkTransaction(root, true); err != nil {
		return "", err
	}
	manifest, err := os.ReadFile(filepath.Join(root, "kaede.toml"))
	if err != nil {
		return "", err
	}
	lockData, err := readOptional(filepath.Join(root, "kaede.lock"))
	if err != nil {
		return "", err
	}
	locked, err := parseLock(lockData)
	if err != nil {
		return "", err
	}
	w, err := loadWorkspace(root, manifest, nil)
	if err != nil {
		return "", err
	}
	if locked.ManifestSHA256 != w.hash && !opt.Frozen {
		return "", fmt.Errorf("LOCK_STALE: kaede.lock does not match resolution inputs; run kaede lock")
	}
	jobs, err := offlineJobs(w, locked)
	if err != nil {
		return "", err
	}
	// 始终使用已锁定的目录。传输选项只决定能否按摘要补取本机缺少的对象。
	input := opt.RegistryDir
	if input == "" {
		input = os.Getenv("KAEDE_REGISTRY_DIR")
	}
	resolution := Options{
		Context: ctx, CacheDir: cache, RegistryDir: input, Progress: opt.Progress,
		Locked: !opt.Frozen, Frozen: opt.Frozen, Offline: opt.Offline, Fetch: opt.Fetch,
	}
	store, err := openRegistry(resolution, w.manifest)
	if err != nil {
		return "", err
	}
	results, closure, err := resolveJobs(w, store, jobs, locked, true, resolution)
	if err != nil {
		return "", err
	}
	if _, err := materializeResolvedPatches(w, results, closure, nil); err != nil {
		return "", err
	}
	byID := make(map[string]*registry.Recipe, len(closure.Packages))
	directByID := make(map[string]*registry.DirectPackage)
	artifactByVariant := make(map[prebuiltSelectionKey]bool)
	var artifacts []registry.OfflineArtifact
	for _, result := range results {
		for _, selected := range result.nodes {
			if selected.recipe != nil {
				byID[selected.id] = selected.recipe
				// 原生配方可在构建时选择不同变体，离线包要保留这些候选，
				// 纯预编译配方则按每个解实际选中的变体和目标收集。
				if selected.manifest.Build.Driver == "native" {
					for i := range selected.manifest.Artifacts {
						variant := &selected.manifest.Artifacts[i]
						identity := prebuiltSelectionKey{selected.recipe, variant.VariantID(), ""}
						if !artifactByVariant[identity] {
							artifacts = append(artifacts, registry.OfflineArtifact{Recipe: selected.recipe, Variant: variant})
							artifactByVariant[identity] = true
						}
					}
				}
			}
			if selected.direct != nil {
				directByID[selected.id] = selected.direct
			}
		}
		for _, key := range orderedPackages(result.state.artifacts) {
			variant, recipe := result.state.artifacts[key], result.nodes[key].recipe
			target := prebuiltTarget(result.job, key)
			identity := prebuiltSelectionKey{recipe, variant.VariantID(), target}
			if !artifactByVariant[identity] {
				artifacts = append(artifacts, registry.OfflineArtifact{Recipe: recipe, Variant: variant, Target: target})
				artifactByVariant[identity] = true
			}
		}
	}
	recipes := make([]*registry.Recipe, 0, len(closure.Packages))
	directs := make([]*registry.DirectPackage, 0, len(directByID))
	for _, lockedPackage := range closure.Packages {
		if lockedPackage.Kind == directKind {
			directs = append(directs, directByID[lockedPackage.ID])
		} else {
			recipes = append(recipes, byID[lockedPackage.ID])
		}
	}
	// 发布导出结果前再次检查根清单、成员、补丁和本地配方，确保仍对应本次读取的锁。
	confirm := func() error {
		if err := unchanged(root, manifest, lockData); err != nil {
			return err
		}
		if err := confirmWorkspaceInputs(w, manifest, nil); err != nil {
			return err
		}
		if err := confirmDirectPorts(results); err != nil {
			return err
		}
		return checkTransaction(root, true)
	}
	protected := []string{input, filepath.Join(root, "kaede.lock")}
	for _, dir := range sortedKeys(w.locals) {
		protected = append(protected, filepath.Join(dir, ".git"), filepath.Join(dir, ".kaede"), filepath.Join(dir, "kaede.toml"))
	}
	return store.ExportOfflineWithArtifacts(ctx, destination, closure.Registries, recipes, directs, artifacts, confirm, protected...)
}

// offlineJobs 检查锁与矩阵任务是否一一对应。导出需要完整工作区，
// 不能只验证当前主机上的活动解。
func offlineJobs(w *workspace, lock *lockFile) ([]job, error) {
	if len(lock.Solutions) == 0 {
		return nil, fmt.Errorf("LOCK_SOLUTION_MISSING: kaede.lock contains no solutions; run kaede lock")
	}
	jobs := w.jobs
	if len(w.manifest.Workspace.ResolveTargets) == 0 && lock.Solutions[0].Host != model.HostTarget() {
		// 隐式矩阵属于创建锁的主机。另一台主机导出时应还原原始主机条件，再验证配方。
		host := lock.Solutions[0].Host
		if !model.SupportedTarget(host) || model.IsWASI(host) {
			return nil, fmt.Errorf("LOCK_INVALID: unsupported implicit lock host %q", host)
		}
		var err error
		jobs, err = w.jobsForRow(model.ResolveTarget{Host: host, Target: host}, "")
		if err != nil {
			return nil, err
		}
	}
	if len(jobs) != len(lock.Solutions) || !hasSolutions(lock, jobs) {
		return nil, fmt.Errorf("LOCK_SOLUTION_MISSING: kaede.lock does not match the complete resolution matrix; run kaede lock")
	}
	return jobs, nil
}
