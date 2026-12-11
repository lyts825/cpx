package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"
)

const directPortManifest = "port.toml"

var errDirectPortMissing = errors.New("the selected workspace port is missing")

// Directory returns the authenticated recipe directory.
func (recipe *Recipe) Directory() string {
	return filepath.Join(recipe.snapshot.store.cache, "ports", recipe.version.PortTreeSHA256)
}

func (pkg *DirectPackage) preparePort(request DirectRequest, expected *DirectPin, stage string) error {
	dir := filepath.Join(stage, "port")
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	err := stageWorkspacePort(request.Directory, request.Port, dir)
	if errors.Is(err, errDirectPortMissing) && expected != nil {
		pkg.portMissing = true
		digest := expected.PortTreeSHA256
		cached := filepath.Join(pkg.store.cache, "ports", digest)
		if exists, err := verifyObject(cached, func(dir string) error {
			return pkg.loadDirectPort(dir, digest)
		}); exists || err != nil {
			if err != nil {
				return err
			}
			return pkg.recipe.snapshot.VerifyRecipePatches(pkg.recipe)
		}
		err = pkg.store.copyLocalRecipe(digest, dir)
		if errors.Is(err, fs.ErrNotExist) {
			return pkg.store.missing(pkg.owner(), "workspace port", digest)
		}
	}
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", pkg.owner(), err)
	}
	pin := ""
	if expected != nil {
		pin = expected.PortTreeSHA256
	}
	if err := pkg.loadDirectPort(dir, pin); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", pkg.owner(), err)
	}
	pin = pkg.pin.PortTreeSHA256
	err = publishWithCleanupContext(pkg.store.ctx, pkg.PortRoot, func(dir string) error {
		return pkg.loadDirectPort(dir, pin)
	}, func(to string) error {
		source, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer source.Close()
		return copyPort(source.FS(), to)
	}, platform.RemoveAll)
	if err != nil {
		return err
	}
	return pkg.recipe.snapshot.VerifyRecipePatches(pkg.recipe)
}

// ConfirmWorkspacePort rechecks a selected workspace recipe before publishing
// a lock or mirror. An already absent frozen recipe may be supplied by its
// authenticated local mirror.
func (pkg *DirectPackage) ConfirmWorkspacePort() (resultErr error) {
	if pkg.portLocation == "" {
		return nil
	}
	stage, err := os.MkdirTemp(pkg.store.cache, ".direct-confirm-")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(stage)) }()
	err = stageWorkspacePort(pkg.portDirectory, pkg.portLocation, stage)
	if errors.Is(err, errDirectPortMissing) && pkg.portMissing {
		return nil
	}
	if err != nil {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s port changed after verification: %w", pkg.owner(), err)
	}
	entries, err := scanTree(stage, false, false)
	if err != nil {
		return err
	}
	if treeDigest(entries) != pkg.pin.PortTreeSHA256 {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s port changed after verification", pkg.owner())
	}
	return nil
}

func (pkg *DirectPackage) loadDirectPort(dir, expected string) error {
	data, err := readMetadataFile(dir, directPortManifest, maxSparsePortManifest)
	if err != nil {
		return err
	}
	entries, err := scanTree(dir, false, false)
	if err != nil {
		return err
	}
	manifest := entries[directPortManifest]
	if manifest.Kind != fileEntry || manifest.SHA256 != digestBytes(data) {
		return fmt.Errorf("workspace port.toml changed while authenticating its recipe tree")
	}
	digest := treeDigest(entries)
	if expected != "" && digest != expected {
		return fmt.Errorf("workspace port tree SHA-256 mismatch: expected %s, got %s", expected, digest)
	}
	port, err := model.ParsePort(data)
	if err != nil {
		return fmt.Errorf("workspace port.toml: %w", err)
	}
	if port.Port.Name != pkg.name || port.Source.Kind != "archive" || port.Source.SHA256 != pkg.pin.ArchiveSHA256 {
		return fmt.Errorf("workspace port must declare the dependency's name and original archive SHA-256")
	}
	overlay, overlaySHA, err := recipeOverlay(entries, port.Source.PatchedTreeSHA256, len(port.Source.Patches))
	if err != nil {
		return err
	}
	version := Version{
		Name: pkg.name, Version: port.Port.Version, Revision: port.Port.Revision,
		ArchiveSHA256: pkg.pin.ArchiveSHA256, SourceTreeSHA256: port.Source.TreeSHA256, PortTreeSHA256: digest,
	}
	// The direct source has already been acquired by its exact URL and hash.
	// This internal snapshot only reuses the recipe patching/cache pipeline.
	snapshot := &Snapshot{Name: "@direct", store: pkg.store}
	pkg.recipe = &Recipe{Port: port, Version: version, snapshot: snapshot, version: version,
		strip: port.Source.StripComponents, plainTar: true, includeFiles: slices.Clone(port.Source.IncludeFiles),
		patches: slices.Clone(port.Source.Patches), patchedTree: port.Source.PatchedTreeSHA256,
		overlay: overlay, overlaySHA256: overlaySHA}
	pkg.Manifest, pkg.Version, pkg.Revision = port, version.Version, version.Revision
	pkg.pin.PortTreeSHA256, pkg.pin.SourceTreeSHA256 = digest, port.Source.TreeSHA256
	pkg.pin.StripComponents, pkg.pin.PatchedTreeSHA256, pkg.pin.OverlaySHA256 = port.Source.StripComponents, port.Source.PatchedTreeSHA256, overlaySHA
	pkg.PortRoot = pkg.recipe.Directory()
	return nil
}

func stageWorkspacePort(base, relative, destination string) error {
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer func() { root.Close() }()
	parts := strings.Split(relative, "/")
	for i, part := range parts {
		info, err := root.Lstat(part)
		if errors.Is(err, fs.ErrNotExist) {
			return errDirectPortMissing
		}
		if err != nil {
			return err
		}
		if i == len(parts)-1 && info.Mode().IsRegular() {
			return stageWorkspacePortFile(root, part, info, destination)
		}
		if !info.IsDir() {
			return fmt.Errorf("workspace port path %q contains a link or nondirectory component", relative)
		}
		next, err := openWorkspacePortDirectory(root, part, info)
		if err != nil {
			return err
		}
		root.Close()
		root = next
	}
	info, err := root.Lstat(directPortManifest)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxSparsePortManifest {
		return fmt.Errorf("workspace port.toml must be a bounded regular file")
	}
	return copyPort(root.FS(), destination)
}

// A file selector includes only the recipe and its companion inputs. A
// directory selector explicitly includes its complete recipe directory.
func stageWorkspacePortFile(root *os.Root, location string, expected fs.FileInfo, destination string) error {
	file, err := root.Open(location)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(expected, info) || !info.Mode().IsRegular() || info.Size() > maxSparsePortManifest {
		return fmt.Errorf("workspace port must be a bounded regular file")
	}
	data, err := readFetchLimit(file, maxSparsePortManifest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(destination, directPortManifest), data, 0o644); err != nil {
		return err
	}
	for _, name := range []string{"patches", overlayDirectory} {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("workspace recipe %s must be a regular directory", name)
		}
		if err := copyWorkspacePortCompanion(root, name, info, filepath.Join(destination, name)); err != nil {
			return err
		}
	}
	return nil
}

func copyWorkspacePortCompanion(root *os.Root, name string, expected fs.FileInfo, destination string) error {
	dir, err := openWorkspacePortDirectory(root, name, expected)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := os.Mkdir(destination, 0o755); err != nil {
		return err
	}
	return copyPort(dir.FS(), destination)
}

func openWorkspacePortDirectory(root *os.Root, name string, expected fs.FileInfo) (*os.Root, error) {
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat(".")
	if err != nil || !os.SameFile(expected, info) {
		dir.Close()
		return nil, fmt.Errorf("workspace port directory %q changed while opening", name)
	}
	return dir, nil
}
