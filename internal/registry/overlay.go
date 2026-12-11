package registry

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type overlayBudget struct {
	entries int
	bytes   int64
}

func (b *overlayBudget) record(name string, directory bool) (bool, error) {
	prefix, relative, _ := strings.Cut(name, "/")
	if foldPath(prefix) != foldPath(overlayDirectory) {
		return false, nil
	}
	if prefix != overlayDirectory || relative == "" && !directory {
		return false, fmt.Errorf("recipe overlay must be a directory named %q", overlayDirectory)
	}
	if relative != "" {
		if !validOverlayPath(relative) {
			return false, fmt.Errorf("unsafe recipe overlay path %q", relative)
		}
		b.entries++
		if b.entries > maxSourceArchiveEntries {
			return false, fmt.Errorf("recipe overlay exceeds %d entries", maxSourceArchiveEntries)
		}
	}
	return !directory, nil
}

func (b *overlayBudget) limit(name string, file io.Reader, size int64) (*io.LimitedReader, error) {
	if size < 0 || size > int64(maxOverlayBytes)-b.bytes {
		return nil, fmt.Errorf("recipe overlay exceeds %d bytes at %q", maxOverlayBytes, name)
	}
	b.bytes += size
	return &io.LimitedReader{R: file, N: size + 1}, nil
}

const (
	overlayDirectory = "overlay"
	maxOverlayBytes  = 64 << 20
)

func validOverlayPath(name string) bool {
	return len(name) <= 1024 && strings.Count(name, "/") < 64 && portablePath(name)
}

// OverlaySHA256 identifies the verified recipe overlay, if present.
func (r *Recipe) OverlaySHA256() string { return r.overlaySHA256 }

func recipeOverlay(entries tree, patchedTree string, patchCount int) (tree, string, error) {
	overlay, err := collectRecipeOverlay(entries)
	if err != nil {
		return nil, "", err
	}
	if len(overlay) == 0 {
		if patchCount == 0 && patchedTree != "" {
			return nil, "", fmt.Errorf("source.patched-tree-sha256 requires an overlay or recipe patches")
		}
		return nil, "", nil
	}
	if !validDigest(patchedTree) {
		return nil, "", fmt.Errorf("source.patched-tree-sha256 is required for a recipe overlay")
	}
	return overlay, treeDigest(overlay), nil
}

func collectRecipeOverlay(entries tree) (tree, error) {
	var overlay tree
	for _, name := range entries.names() {
		first, relative, _ := strings.Cut(name, "/")
		if foldPath(first) != foldPath(overlayDirectory) {
			continue
		}
		if first != overlayDirectory {
			return nil, fmt.Errorf("recipe overlay must use the exact directory name %q", overlayDirectory)
		}
		entry := entries[name]
		if relative == "" {
			if entry.Kind != directoryEntry {
				return nil, fmt.Errorf("recipe overlay %q must be a directory", name)
			}
			continue
		}
		if !validOverlayPath(relative) || entry.Kind != directoryEntry && entry.Kind != fileEntry {
			return nil, fmt.Errorf("invalid recipe overlay entry %q: expected a portable regular file or directory", name)
		}
		if overlay == nil {
			overlay = make(tree)
		}
		if len(overlay) >= maxSourceArchiveEntries {
			return nil, fmt.Errorf("recipe overlay exceeds %d entries", maxSourceArchiveEntries)
		}
		overlay[relative] = entry
	}
	return overlay, nil
}

func computePatchedTree(base string, logical tree, recipeDir string, overlay tree, patches []verifiedPatch) (string, error) {
	return inspectPatchedTree(base, logical, recipeDir, overlay, patches, nil)
}

func inspectPatchedTree(base string, logical tree, recipeDir string, overlay tree, patches []verifiedPatch, inspect func(*sourceEdits) error) (string, error) {
	if len(overlay)+len(patches) == 0 {
		if inspect != nil {
			return "", inspect(newSourceEdits(base, logical))
		}
		return "", nil
	}
	edit := newSourceEdits(base, logical)
	digest, resolved, err := edit.applyRecipeEdits(recipeDir, overlay, patches)
	if err != nil {
		return "", err
	}
	if len(overlay) != 0 {
		if err := edit.checkOverlayOutput(resolved); err != nil {
			return "", fmt.Errorf("ARTIFACT_UNTRUSTED: overlaid source tree: %w", err)
		}
	}
	if inspect != nil {
		return digest, inspect(edit)
	}
	return digest, nil
}

func (edit *sourceEdits) applyRecipeEdits(recipeDir string, overlay tree, patches []verifiedPatch) (string, map[string]string, error) {
	if err := edit.applyOverlay(recipeDir, overlay); err != nil {
		return "", nil, fmt.Errorf("ARTIFACT_UNTRUSTED: apply recipe overlay: %w", err)
	}
	if err := edit.applyPatches(patches); err != nil {
		return "", nil, err
	}
	resolved, err := edit.logical.resolveLinks()
	if err != nil {
		return "", nil, fmt.Errorf("ARTIFACT_UNTRUSTED: recipe edits produced an invalid source link: %w", err)
	}
	return treeDigest(edit.logical), resolved, nil
}

func (edit *sourceEdits) checkOverlayOutput(resolved map[string]string) error {
	var output extractor
	fileSizes := make(map[string]int64)
	for _, name := range edit.logical.names() {
		if edit.logical[name].Kind != fileEntry {
			continue
		}
		data, changed := edit.changed[name]
		size := int64(len(data))
		if !changed {
			info, err := os.Lstat(filepath.Join(edit.base, filepath.FromSlash(name)))
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("original source path %q is no longer an ordinary file", name)
			}
			size = info.Size()
		}
		if err := output.chargeOutput(name, size); err != nil {
			return err
		}
		fileSizes[name] = size
	}
	// Windows materializes source links as ordinary files and directories.
	if runtime.GOOS == "windows" && len(resolved) != 0 {
		_, copies, err := edit.logical.copyLayout(resolved)
		if err != nil {
			return err
		}
		for name, original := range copies {
			if err := output.chargeOutput(name, fileSizes[original]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (edit *sourceEdits) applyOverlay(recipeDir string, overlay tree) error {
	remaining := int64(maxOverlayBytes)
	for _, name := range overlay.names() {
		entry := overlay[name]
		if err := edit.validateParents(name, true); err != nil {
			return err
		}
		if err := checkPath(edit.names, name); err != nil {
			return err
		}
		previous, exists := edit.logical[name]
		if exists && previous.Kind != entry.Kind {
			return fmt.Errorf("overlay entry %q conflicts with an existing source file type", name)
		}
		if !exists && len(edit.logical) >= maxSourceArchiveEntries {
			return fmt.Errorf("overlaid tree exceeds %d entries", maxSourceArchiveEntries)
		}
		if entry.Kind == fileEntry {
			file := filepath.Join(overlayDirectory, filepath.FromSlash(name))
			data, err := boundedPatchFile(recipeDir, file, remaining)
			if err != nil {
				return fmt.Errorf("read overlay file %q: %w", name, err)
			}
			if digestBytes(data) != entry.SHA256 {
				return fmt.Errorf("overlay file %q changed after recipe verification", name)
			}
			remaining -= int64(len(data))
			edit.changed[name] = data
			edit.size += len(data)
		}
		edit.logical[name] = entry
	}
	return nil
}
