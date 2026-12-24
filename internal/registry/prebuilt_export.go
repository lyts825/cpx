package registry

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"kaede/internal/model"
)

// verifyMirrorPrebuilt 查找镜像实际携带的预编译变体并逐项核验。允许镜像只带部分目标，
// 但声明了产物的配方至少要有一个可验证的归档。
func (s *Snapshot) verifyMirrorPrebuilt(ctx context.Context, recipe *Recipe) error {
	if len(recipe.artifacts) == 0 {
		return nil
	}
	verified := false
	for _, artifact := range recipe.artifacts {
		if err := ctx.Err(); err != nil {
			return err
		}
		paths := []string{sparseArchivePath(artifact.SHA256), filepath.Join("archives", artifact.SHA256)}
		for _, suffix := range sourceArchiveSuffixes {
			paths = append(paths, filepath.Join("archives", artifact.SHA256+suffix))
		}
		for _, path := range paths {
			file, err := openRegular(s.store.local, path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: prebuilt SDK %s: %w", artifact.SHA256, err)
			}
			if err := file.Close(); err != nil {
				return err
			}
			if _, err := s.MaterializePrebuilt(recipe, &artifact, "", nil); err != nil {
				return err
			}
			verified = true
			break
		}
	}
	if !verified {
		return s.store.missing(recipe.version.id(s.Name), "prebuilt SDK archive", "")
	}
	return nil
}

// OfflineArtifact 将选中的 SDK 变体、构建目标和已认证配方关联起来，
// 作为离线导出的核验依据。
type OfflineArtifact struct {
	Recipe  *Recipe
	Variant *model.PrebuiltArtifact
	Target  string
}

// stageOfflineArtifacts 先验证选定变体属于当前仓库并满足目标，再按摘要去重复制原始归档。
// 存在分离回执证明时一并导出。
func (s *Store) stageOfflineArtifacts(ctx context.Context, stage string, artifacts []OfflineArtifact) error {
	objects := make(map[string]bool)
	if entries, err := os.ReadDir(filepath.Join(stage, "archives")); err == nil {
		for _, entry := range entries {
			objects[filepath.Join("archives", entry.Name())] = true
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, selected := range artifacts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !s.ownsOfflineRecipe(selected.Recipe) || selected.Variant == nil {
			return fmt.Errorf("LOCK_INVALID: offline prebuilt artifact lacks its authenticated recipe")
		}
		recipe, variant := selected.Recipe, selected.Variant
		if _, err := recipe.snapshot.MaterializePrebuilt(recipe, variant, selected.Target, nil); err != nil {
			return err
		}
		relative := filepath.Join("archives", variant.SHA256)
		if !objects[relative] {
			source, err := recipe.snapshot.prebuiltArchive(recipe, variant)
			if err != nil {
				return err
			}
			destination := filepath.Join(stage, relative)
			if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
				return err
			}
			if err := copyOfflineSource(ctx, source, destination, variant.SHA256, false); err != nil {
				return err
			}
			objects[relative] = true
		}
		if variant.ReceiptProofSHA256 != "" {
			if err := s.stageSignatureProof(ctx, stage, variant.ReceiptProofSHA256, objects); err != nil {
				return err
			}
		}
	}
	return nil
}
