package resolve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/registry"
)

// ExportOffline publishes the registry materials needed by all solutions in
// the existing workspace lock. It never writes a new resolution.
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
	manifest, err := os.ReadFile(filepath.Join(root, "cpx.toml"))
	if err != nil {
		return "", err
	}
	lockData, err := readOptional(filepath.Join(root, "cpx.lock"))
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
		return "", fmt.Errorf("LOCK_STALE: cpx.lock does not match resolution inputs; run cpx lock")
	}
	jobs, err := offlineJobs(w, locked)
	if err != nil {
		return "", err
	}
	// Export always uses the pinned catalog. The flags decide whether an
	// absent object may be fetched from the configured sources by digest.
	input := opt.RegistryDir
	if input == "" {
		input = os.Getenv("CPX_REGISTRY_DIR")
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
	protected := []string{input, filepath.Join(root, "cpx.lock")}
	for _, dir := range sortedKeys(w.locals) {
		protected = append(protected, filepath.Join(dir, ".git"), filepath.Join(dir, ".cpx"), filepath.Join(dir, "cpx.toml"))
	}
	return store.ExportOfflineWithArtifacts(ctx, destination, closure.Registries, recipes, directs, artifacts, confirm, protected...)
}

func offlineJobs(w *workspace, lock *lockFile) ([]job, error) {
	if len(lock.Solutions) == 0 {
		return nil, fmt.Errorf("LOCK_SOLUTION_MISSING: cpx.lock contains no solutions; run cpx lock")
	}
	jobs := w.jobs
	if len(w.manifest.Workspace.ResolveTargets) == 0 && lock.Solutions[0].Host != model.HostTarget() {
		// An implicit matrix belongs to the host that created the lock.
		// Export can authenticate those recipes on any supported host.
		host := lock.Solutions[0].Host
		if !model.SupportedTarget(host) || host == model.WASITarget {
			return nil, fmt.Errorf("LOCK_INVALID: unsupported implicit lock host %q", host)
		}
		var err error
		jobs, err = w.jobsForRow(model.ResolveTarget{Host: host, Target: host}, "")
		if err != nil {
			return nil, err
		}
	}
	if len(jobs) != len(lock.Solutions) || !hasSolutions(lock, jobs) {
		return nil, fmt.Errorf("LOCK_SOLUTION_MISSING: cpx.lock does not match the complete resolution matrix; run cpx lock")
	}
	return jobs, nil
}
