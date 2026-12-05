package resolve

import (
	"fmt"

	"cpx/internal/model"
	"cpx/internal/registry"
)

type prebuiltSelectionKey struct {
	recipe          *registry.Recipe
	variant, target string
}

func preparePrebuilt(results []resolved, holdSource func(func() error)) (resultErr error) {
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
		for _, key := range orderedPackages(result.state.artifacts) {
			c, variant := result.nodes[key], result.state.artifacts[key]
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

func prebuiltTarget(j job, key packageKey) string {
	if key.context == "host" {
		return j.row.Host
	}
	return j.row.Target
}
