package registry

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"cpx/internal/model"
)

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

// OfflineArtifact associates a selected SDK variant with its authenticated recipe.
type OfflineArtifact struct {
	Recipe  *Recipe
	Variant *model.PrebuiltArtifact
	Target  string
}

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
		if selected.Recipe == nil || selected.Recipe.snapshot == nil || selected.Recipe.snapshot.store != s || selected.Variant == nil {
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
