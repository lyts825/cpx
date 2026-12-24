package registry

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"kaede/internal/model"
	"kaede/internal/sdk"
)

// ArtifactPin 提取锁文件所需的变体与各层摘要，不把可替换的下载地址当作产物身份。
func ArtifactPin(a *model.PrebuiltArtifact) ArtifactReference {
	return ArtifactReference{Variant: a.VariantID(), SHA256: a.SHA256, TreeSHA256: a.TreeSHA256,
		ReceiptSHA256: a.ReceiptSHA256, ReceiptProofSHA256: a.ReceiptProofSHA256}
}

// InspectPrebuiltArchive 在全新的私有暂存目录中检查待发布 SDK。
// 只有归档、目录树、回执、包身份、ABI 和许可文件均验证通过，才把补齐的摘要写回调用方。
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

// unpackPrebuiltArchive 仅接受目录和常规文件构成的 SDK，解包时拒绝链接。
// 未提供树摘要的发布草稿从实际逻辑条目计算该值。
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

// loadPrebuiltSDK 加载 SDK 时先比对原始回执摘要，再调用可选的签名验证器。
// 随后检查目标条件和组件 ABI，并记录本次选择的变体。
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

// verifyPrebuiltIdentity 要求 SDK 至少提供一个对应包的组件，核对版本与已声明的修订号。
// C 接口需有明确边界，非纯头文件的 C++ 组件还要匹配运行库。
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

// MaterializePrebuilt 只打开属于该已认证配方的预编译变体。
// 校验归档、目录树、回执和目标接口，调用方通过 hold 将保护资源保留到依赖图使用结束。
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
	// 后续使用配方中保留的原始变体，复制可变条件和下载地址，避免调用方替换获取来源。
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
	// 不论新安装还是缓存命中，都需按本次目标和配方接口重新加载 SDK。
	return load(prefix)
}

// verifyPrebuiltPaths 对配方与 SDK 同时提供的目标，
// 核对头文件和库等路径是否与已验证的组件接口一致。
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

// prebuiltArchive 按预编译包的传输摘要和配方允许的候选地址获取原始 SDK 归档。
func (s *Snapshot) prebuiltArchive(recipe *Recipe, variant *model.PrebuiltArtifact) (string, error) {
	return s.store.sourceObjectFrom(s.Name, recipe.version.id(s.Name)+" prebuilt SDK", variant.SHA256, false, variant.URLs)
}
