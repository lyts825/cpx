package model

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

const MaxPatchBytes = 16 << 20

type Patch struct {
	Path   string `toml:"path"`
	SHA256 string `toml:"sha256"`
}

// SourcePatches records the verified patch order and both tree identities.
type SourcePatches struct {
	SHA256              []string
	OverlaySHA256       string `json:",omitempty"`
	OriginalTreeSHA256  string
	EffectiveTreeSHA256 string
}

func validateWorkspacePatches(patches map[string][]Patch) error {
	for _, name := range sortedKeys(patches) {
		registry, pkg, ok := strings.Cut(name, "/")
		if !ok || !ValidName(registry) || !ValidName(pkg) {
			return fmt.Errorf("patches.%q: expected a registry/name package", name)
		}
		entries := patches[name]
		if len(entries) == 0 {
			return fmt.Errorf("patches.%q: declare at least one patch", name)
		}
		for i, entry := range entries {
			if err := validatePatch(entry); err != nil {
				return fmt.Errorf("patches.%q[%d]: %w", name, i, err)
			}
			entries[i].SHA256 = strings.ToLower(entry.SHA256)
		}
	}
	return nil
}

func validatePatch(patch Patch) error {
	if err := validatePath(patch.Path, false, false); err != nil {
		return err
	}
	if patch.Path == "." || path.Clean(patch.Path) != patch.Path {
		return fmt.Errorf("patch path %q must be a normalized workspace-relative path", patch.Path)
	}
	if !validDigest(patch.SHA256) {
		return fmt.Errorf("patch.sha256 must contain 64 hexadecimal digits")
	}
	return nil
}

func validateRecipePatches(source *Source) error {
	// A recipe overlay can also supply the patched tree. The registry checks
	// whether the authenticated recipe directory actually has that overlay.
	if (len(source.Patches) != 0 || source.PatchedTreeSHA256 != "") && !validDigest(source.PatchedTreeSHA256) {
		return fmt.Errorf("source.patched-tree-sha256 must contain 64 hexadecimal digits for recipe edits")
	}
	source.PatchedTreeSHA256 = strings.ToLower(source.PatchedTreeSHA256)
	for i, patch := range source.Patches {
		if !validDigest(patch) {
			return fmt.Errorf("source.patches[%d] must be a SHA-256 digest", i)
		}
		source.Patches[i] = strings.ToLower(patch)
	}
	return nil
}

// ReadWorkspacePatch confines the read to the workspace, rejects symlinks at
// each component, and returns only size-bounded bytes that match the pin.
func ReadWorkspacePatch(root string, patch Patch) ([]byte, error) {
	if err := validatePatch(patch); err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { dir.Close() }()
	parts := strings.Split(patch.Path, "/")
	for _, name := range parts[:len(parts)-1] {
		local, err := openPatchDirectory(dir, name)
		if err != nil {
			return nil, err
		}
		dir.Close()
		dir = local
	}
	name := parts[len(parts)-1]
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxPatchBytes {
		return nil, fmt.Errorf("patch %q must be an ordinary file of at most %d bytes", patch.Path, MaxPatchBytes)
	}
	file, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("patch %q changed while opening", patch.Path)
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxPatchBytes+1))
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	actual := hex.EncodeToString(digest[:])
	if len(data) > MaxPatchBytes || actual != strings.ToLower(patch.SHA256) {
		return nil, fmt.Errorf("patch %q does not match SHA-256 %s (read %s)", patch.Path, patch.SHA256, actual)
	}
	return data, nil
}

func openPatchDirectory(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode().Type() != os.ModeDir {
		return nil, fmt.Errorf("patch directory %q must be an ordinary directory", name)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		child.Close()
		return nil, fmt.Errorf("patch directory %q changed while opening", name)
	}
	return child, nil
}
