package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"

	"cpx/internal/platform"
)

// MaterializeGeneratedTree seals a deterministic, file-only tree under base.
// Keep the returned lease until tools finish reading its path.
func MaterializeGeneratedTree(ctx context.Context, base string, files map[string][]byte) (directory, digest string, release func() error, resultErr error) {
	logical := make(tree, len(files))
	names := make(map[string]string)
	for name, contents := range files {
		if err := checkPath(names, name); err != nil {
			return "", "", nil, err
		}
		if previous, ok := logical[name]; ok && previous.Kind != fileEntry {
			return "", "", nil, fmt.Errorf("generated file %q conflicts with a directory", name)
		}
		logical[name] = treeEntry{Kind: fileEntry, SHA256: digestBytes(contents)}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if err := checkPath(names, parent); err != nil {
				return "", "", nil, err
			}
			if previous, ok := logical[parent]; ok && previous.Kind != directoryEntry {
				return "", "", nil, fmt.Errorf("generated directory %q conflicts with a file", parent)
			}
			logical[parent] = treeEntry{Kind: directoryEntry}
		}
	}
	if len(logical) == 0 {
		return "", "", nil, fmt.Errorf("generated tree needs at least one file")
	}
	digest = treeDigest(logical)
	destination := filepath.Join(base, digest)
	var pins *sourcePins
	if runtime.GOOS == "windows" {
		pins = new(sourcePins)
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, pins.close())
		}
	}()
	verify := func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if dir == destination {
			return verifyPinnedSource(dir, digest, pins)
		}
		return verifySource(dir, digest)
	}
	create := func(stage string) error {
		for _, name := range logical.names() {
			if err := ctx.Err(); err != nil {
				return err
			}
			file := filepath.Join(stage, "tree", filepath.FromSlash(name))
			if logical[name].Kind == directoryEntry {
				if err := os.MkdirAll(file, 0o755); err != nil {
					return err
				}
			} else if err := platform.WriteFile(file, files[name], 0o644); err != nil {
				return err
			}
		}
		record, err := json.Marshal(logical)
		if err != nil {
			return err
		}
		if err := platform.WriteFile(filepath.Join(stage, "tree.json"), record, 0o644); err != nil {
			return err
		}
		return sealSource(stage)
	}
	if err := publishWithCleanupContext(ctx, destination, verify, create, removeSourceObject); err != nil {
		return "", "", nil, err
	}
	if pins != nil && len(pins.files) == 0 {
		if err := verify(destination); err != nil {
			return "", "", nil, fmt.Errorf("ARTIFACT_UNTRUSTED: generated object %s: %w", digest, err)
		}
	}
	return filepath.Join(destination, "tree"), digest, pins.close, nil
}

// VerifyGeneratedTree rechecks the sealed tree before publishing its products.
func VerifyGeneratedTree(ctx context.Context, directory, digest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := verifySource(filepath.Dir(directory), digest); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: generated object %s: %w", digest, err)
	}
	return nil
}
