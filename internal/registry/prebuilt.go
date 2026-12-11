package registry

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"cpx/internal/model"
	"cpx/internal/sdk"
)

func ArtifactPin(a *model.PrebuiltArtifact) ArtifactReference {
	return ArtifactReference{Variant: a.VariantID(), SHA256: a.SHA256, TreeSHA256: a.TreeSHA256,
		ReceiptSHA256: a.ReceiptSHA256, ReceiptProofSHA256: a.ReceiptProofSHA256}
}

// InspectPrebuiltArchive validates a local SDK intended for publication and
// fills missing pins. Scratch must be a fresh private directory.
func InspectPrebuiltArchive(ctx context.Context, archivePath, scratchDir, name, version string, revision int, artifact *model.PrebuiltArtifact, verifyReceipt func([]byte) ([]byte, error)) error {
	verified := *artifact
	if err := model.ValidatePrebuiltArtifactDraft(&verified); err != nil {
		return err
	}
	file, err := openRegular(filepath.Dir(archivePath), filepath.Base(archivePath))
	if err != nil {
		return err
	}
	actual, _, err := hashSourceArchive(file)
	file.Close()
	if err != nil {
		return err
	}
	if verified.SHA256 != "" && verified.SHA256 != actual {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: prebuilt archive SHA-256 mismatch: expected %s, got %s", verified.SHA256, actual)
	}
	verified.SHA256 = actual
	if err := unpackPrebuiltArchive(archivePath, scratchDir, &verified); err != nil {
		return err
	}
	pkg, err := loadPrebuiltSDK(ctx, filepath.Join(scratchDir, "tree"), name, version, revision, &verified, verifyReceipt)
	if err != nil {
		return err
	}
	for _, component := range pkg.Components {
		if component.Package != name {
			continue
		}
		for _, license := range component.Licenses {
			info, err := os.Stat(filepath.Join(pkg.Root, filepath.FromSlash(license)))
			if err != nil {
				return err
			}
			if info.Size() > 0 {
				*artifact = verified
				return nil
			}
		}
	}
	return fmt.Errorf("ARTIFACT_UNTRUSTED: prebuilt SDK package %q has no verified license files", name)
}

func unpackPrebuiltArchive(archivePath, stage string, artifact *model.PrebuiltArtifact) error {
	err := extractArchiveWithLayout(archivePath, stage, 0, artifact.SHA256, artifact.TreeSHA256, true, func(archive *extractor) error {
		for name, entry := range archive.entries {
			if entry.Kind != directoryEntry && entry.Kind != fileEntry {
				return fmt.Errorf("prebuilt SDK member %q must be a regular file or directory", name)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if artifact.TreeSHA256 == "" {
		entries, err := loadSourceTreeRecord(stage)
		if err != nil {
			return err
		}
		artifact.TreeSHA256 = treeDigest(entries)
	}
	return nil
}

func loadPrebuiltSDK(ctx context.Context, prefix, name, version string, revision int, artifact *model.PrebuiltArtifact, verifyReceipt func([]byte) ([]byte, error)) (*model.PrebuiltPackage, error) {
	pkg, err := sdk.LoadWithReceipt(ctx, prefix, "", func(data []byte) ([]byte, error) {
		actual := digestBytes(data)
		if artifact.ReceiptSHA256 != "" && artifact.ReceiptSHA256 != actual {
			return nil, fmt.Errorf("build receipt SHA-256 mismatch: expected %s, got %s", artifact.ReceiptSHA256, actual)
		}
		if verifyReceipt != nil {
			return verifyReceipt(data)
		}
		return data, nil
	})
	if err != nil {
		return nil, err
	}
	artifact.ReceiptSHA256 = pkg.Files[sdk.BuildReceiptPath].SHA256
	for _, condition := range []struct{ key, actual string }{
		{"target", pkg.Target}, {"os", model.OSForTarget(pkg.Target)}, {"arch", model.ArchForTarget(pkg.Target)},
	} {
		if want := artifact.When[condition.key]; want != "" && want != condition.actual {
			return nil, fmt.Errorf("RUNTIME_ABI_CONFLICT: prebuilt SDK target %s does not satisfy artifact condition %s=%s", pkg.Target, condition.key, want)
		}
	}
	if err := verifyPrebuiltIdentity(pkg, name, version, revision, artifact.ABIContract); err != nil {
		return nil, err
	}
	pkg.Package = name
	pkg.Artifact = artifact
	return pkg, nil
}

func verifyPrebuiltIdentity(pkg *model.PrebuiltPackage, name, version string, revision int, abi model.PrebuiltABI) error {
	found := false
	for _, component := range pkg.Components {
		if component.Package != name {
			continue
		}
		found = true
		if component.Version != version || component.Revision != 0 && component.Revision != revision {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK component %s/%s has a different package version or revision", name, component.Name)
		}
		if abi.ABI == "c" && component.CXX && !component.CABI {
			return fmt.Errorf("RUNTIME_ABI_CONFLICT: prebuilt component %s/%s does not establish a C ABI boundary", name, component.Name)
		}
		if abi.ABI == "c++" && component.CXX && component.Kind != "header-only" && component.Runtime != abi.CXXRuntime {
			return fmt.Errorf("RUNTIME_ABI_CONFLICT: prebuilt component %s/%s uses C++ runtime %q, wanted %q", name, component.Name, component.Runtime, abi.CXXRuntime)
		}
	}
	if !found {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK does not provide recipe package %q", name)
	}
	return nil
}

// MaterializePrebuilt verifies and opens the package variant selected from this
// authenticated recipe. The caller holds the lease for the graph lifetime.
func (s *Snapshot) MaterializePrebuilt(recipe *Recipe, variant *model.PrebuiltArtifact, target string, hold func(func() error)) (*model.PrebuiltPackage, error) {
	if err := s.checkRecipe(recipe); err != nil {
		return nil, err
	}
	if variant == nil {
		return nil, fmt.Errorf("LOCK_INVALID: no prebuilt artifact selected for %s", recipe.version.id(s.Name))
	}
	index := slices.IndexFunc(recipe.artifacts, func(a model.PrebuiltArtifact) bool {
		return a.VariantID() == variant.VariantID() && ArtifactPin(&a) == ArtifactPin(variant)
	})
	if index < 0 {
		return nil, fmt.Errorf("LOCK_INVALID: prebuilt artifact does not belong to recipe %s", recipe.version.id(s.Name))
	}
	artifact := recipe.artifacts[index]
	artifact.When, artifact.URLs = maps.Clone(artifact.When), slices.Clone(artifact.URLs)
	if err := ArtifactPin(&artifact).Validate(); err != nil {
		return nil, err
	}
	verifyReceipt := func(data []byte) ([]byte, error) {
		return recipe.VerifyArtifactReceipt(artifact.VariantID(), artifact.ReceiptProofSHA256, data)
	}
	load := func(prefix string) (*model.PrebuiltPackage, error) {
		pkg, err := loadPrebuiltSDK(s.store.ctx, prefix, recipe.version.Name, recipe.version.Version, recipe.version.Revision, &artifact, verifyReceipt)
		if err != nil {
			return nil, err
		}
		if target != "" && pkg.Target != target {
			return nil, fmt.Errorf("RUNTIME_ABI_CONFLICT: prebuilt SDK %s was built for %s, wanted %s", recipe.version.id(s.Name), pkg.Target, target)
		}
		return pkg, verifyPrebuiltPaths(pkg, recipe.Port.Targets)
	}
	dest := filepath.Join(s.store.cache, "prebuilt", artifact.TreeSHA256)
	prefix, err := s.store.cacheVerifiedTree(recipe.version.id(s.Name), artifact.TreeSHA256, []string{dest}, hold, func(stage string) error {
		archive, err := s.prebuiltArchive(recipe, &artifact)
		if err != nil {
			return err
		}
		if err := unpackPrebuiltArchive(archive, stage, &artifact); err != nil {
			return err
		}
		_, err = load(filepath.Join(stage, "tree"))
		return err
	})
	if err != nil {
		return nil, err
	}
	return load(prefix)
}

func verifyPrebuiltPaths(pkg *model.PrebuiltPackage, targets []model.Target) error {
	for _, target := range targets {
		component, exists := pkg.Components[pkg.Package+"/"+target.Name]
		if !exists {
			continue
		}
		if !target.MatchesPrebuiltFiles(component) {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: prebuilt paths for %s/%s differ from the verified SDK interface", pkg.Package, target.Name)
		}
	}
	return nil
}

func (s *Snapshot) prebuiltArchive(recipe *Recipe, variant *model.PrebuiltArtifact) (string, error) {
	return s.store.sourceObjectFrom(s.Name, recipe.version.id(s.Name)+" prebuilt SDK", variant.SHA256, false, variant.URLs)
}
