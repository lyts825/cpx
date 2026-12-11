package resolve

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"cpx/internal/model"
	"cpx/internal/registry"
)

type prebuiltSelectionKey struct {
	recipe          *registry.Recipe
	variant, target string
}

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
	if len(c.manifest.Artifacts) == 0 && !slices.ContainsFunc(c.manifest.Targets, func(t model.Target) bool {
		return model.LibraryTarget(t.Kind) && t.Kind != "header-only"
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

func prebuiltRuntime(result resolved, target string, profile model.Profile) string {
	if target == model.MSVCTarget {
		if profile.CRT == "MD" || profile.CRT == "MDd" {
			return "shared"
		}
		return "static"
	}
	shared := func(t model.Target) bool {
		return t.Kind == "sharedlib" || t.Kind == "lib" && profile.Linkage == "shared"
	}
	if shared(result.job.target) {
		return "shared"
	}
	for key, selected := range result.nodes {
		if key.context == "host" {
			continue
		}
		roots := dependencyRoots(selected.manifest, result.state.requirements[key], key.context, func(t model.Target) bool {
			return model.MatchesFeatureConditions(t.When, result.job.row.Host, target, result.job.row.Conditions, result.state.features[key])
		})
		if slices.ContainsFunc(roots, shared) {
			return "shared"
		}
	}
	return "static"
}

func sourceArchivePinned(closure *lockFile, id string) bool {
	if closure == nil {
		return false
	}
	pin := closure.pkg(id)
	return pin != nil && digestValid(pin.ArchiveSHA256) && digestValid(pin.SourceTreeSHA256)
}

func prebuiltTarget(j job, key packageKey) string {
	if key.context == "host" {
		return j.row.Host
	}
	return j.row.Target
}
