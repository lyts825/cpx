package registry

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"
)

type DirectRequest struct {
	Name, URL, SHA256, Port, Directory string
}

type DirectPin struct {
	ArchiveSHA256, SourceTreeSHA256, PortTreeSHA256  string
	ManifestSHA256, PatchedTreeSHA256, OverlaySHA256 string
	StripComponents                                  int
}

// DirectPackage is derived from one verified archive and its selected manifest.
type DirectPackage struct {
	Manifest *model.Manifest
	Pin      DirectPin
	Version  string
	Revision int
	Dir      string
	PortRoot string

	store   *Store
	name    string
	pin     DirectPin
	archive string
	recipe  *Recipe

	portDirectory string
	portLocation  string
	portMissing   bool
}

// ResolveDirect authenticates a direct archive without consulting a registry
// index. When replaying a lock, it also proves the pinned logical tree and
// manifest came from that archive and the workspace's selected recipe.
func (s *Store) ResolveDirect(request DirectRequest, expected *DirectPin) (_ *DirectPackage, resultErr error) {
	if !model.ValidName(request.Name) || !validDigest(request.SHA256) || model.ValidateSourceURL(request.URL) != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: a direct dependency requires a name, source URL and raw archive SHA-256")
	}
	if request.Port != "" && (!portablePath(request.Port) || len(request.Port) > 1024 ||
		strings.Count(request.Port, "/") >= 64 || !filepath.IsAbs(request.Directory)) {
		return nil, fmt.Errorf("MANIFEST_INVALID: direct dependency %s has an invalid workspace port location", request.Name)
	}
	if expected != nil && !validDirectPin(request, *expected) {
		return nil, fmt.Errorf("LOCK_INVALID: invalid direct dependency pins for %s", request.Name)
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.cache, 0o755); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(s.cache, ".direct-")
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(stage)) }()
	pkg := &DirectPackage{store: s, name: request.Name}
	pkg.pin.ArchiveSHA256 = request.SHA256
	if request.Port != "" {
		pkg.portDirectory, pkg.portLocation = request.Directory, request.Port
		if err := pkg.preparePort(request, expected, stage); err != nil {
			return nil, err
		}
		if expected != nil && pkg.pin != *expected {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: direct dependency %s recipe differs from the lock", request.Name)
		}
	}
	pkg.archive, err = s.sourceObjectFrom("", pkg.owner(), request.SHA256, false, []string{request.URL})
	if err != nil {
		return nil, err
	}
	if pkg.recipe == nil {
		if err := pkg.readEmbedded(stage, expected); err != nil {
			return nil, err
		}
	} else {
		port := pkg.recipe.Port.Source
		if err := extractSelectedArchiveFormat(s.ctx, pkg.archive, stage, port.StripComponents, port.IncludeFiles, pkg.pin.ArchiveSHA256, port.TreeSHA256, true); err != nil {
			return nil, err
		}
	}
	if expected != nil && *expected != pkg.pin {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: direct dependency %s archive or manifest differs from the lock", request.Name)
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	pkg.Dir, err = s.cacheSource(pkg.owner(), pkg.pin.SourceTreeSHA256, nil, func(destination string) error {
		if err := platform.Rename(filepath.Join(stage, "tree"), filepath.Join(destination, "tree")); err != nil {
			return err
		}
		return platform.Rename(filepath.Join(stage, "tree.json"), filepath.Join(destination, "tree.json"))
	})
	if err != nil {
		return nil, err
	}
	if pkg.recipe != nil {
		pkg.Dir, err = pkg.Materialize(nil)
		if err != nil {
			return nil, err
		}
	}
	pkg.Pin = pkg.pin
	return pkg, nil
}

func validDirectPin(request DirectRequest, pin DirectPin) bool {
	if pin.ArchiveSHA256 != request.SHA256 || !validDigest(pin.SourceTreeSHA256) {
		return false
	}
	if request.Port == "" {
		return validDigest(pin.ManifestSHA256) && pin.PortTreeSHA256 == "" && pin.PatchedTreeSHA256 == "" &&
			pin.OverlaySHA256 == "" && (pin.StripComponents == 0 || pin.StripComponents == 1)
	}
	return pin.ManifestSHA256 == "" && validDigest(pin.PortTreeSHA256) && pin.StripComponents >= 0 && pin.StripComponents <= 2 &&
		(pin.PatchedTreeSHA256 == "" || validDigest(pin.PatchedTreeSHA256)) &&
		(pin.OverlaySHA256 == "" || validDigest(pin.OverlaySHA256) && pin.PatchedTreeSHA256 != "")
}

func (pkg *DirectPackage) owner() string {
	return "direct dependency " + pkg.name
}

// Materialize retains the same verified root for the lifetime of a build.
func (pkg *DirectPackage) Materialize(hold func(func() error)) (string, error) {
	if pkg.recipe != nil {
		dir, _, err := pkg.recipe.snapshot.MaterializePatched(pkg.recipe, "", nil, pkg.pin.PatchedTreeSHA256, hold)
		return dir, err
	}
	return pkg.store.cacheSource(pkg.owner(), pkg.pin.SourceTreeSHA256, hold, func(stage string) error {
		return extractArchiveWithLayout(pkg.archive, stage, pkg.pin.StripComponents, pkg.pin.ArchiveSHA256, pkg.pin.SourceTreeSHA256, true, nil)
	})
}

func (pkg *DirectPackage) readEmbedded(stage string, expected *DirectPin) error {
	var treePin string
	if expected != nil {
		treePin = expected.SourceTreeSHA256
	}
	if err := extractArchiveWithLayout(pkg.archive, stage, 0, pkg.pin.ArchiveSHA256, treePin, true, func(x *extractor) error {
		stripped, err := directArchiveRoot(x, stage)
		pkg.pin.StripComponents = stripped
		return err
	}); err != nil {
		return err
	}
	logical, err := loadSourceTreeRecord(stage)
	if err != nil {
		return err
	}
	pkg.pin.SourceTreeSHA256 = treeDigest(logical)
	data, err := readMetadataFile(filepath.Join(stage, "tree"), "cpx.toml", maxSparsePortManifest)
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: embedded cpx.toml: %w", err)
	}
	manifest, err := model.ParseManifest(data)
	if err != nil {
		return fmt.Errorf("MANIFEST_INVALID: embedded cpx.toml for %s: %w", pkg.name, err)
	}
	if manifest.Package.Name != pkg.name {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: direct dependency %s does not match the embedded package name", pkg.name)
	}
	// A downloaded dependency cannot install policy for the consumer.
	if len(manifest.Registries)+len(manifest.Mirrors)+len(manifest.Workspace.Members)+len(manifest.Overrides)+len(manifest.Patches) != 0 {
		return fmt.Errorf("MANIFEST_INVALID: embedded cpx.toml for %s must describe a standalone dependency", pkg.name)
	}
	pkg.Manifest, pkg.Version, pkg.Revision = manifest, manifest.Package.Version, 1
	pkg.pin.ManifestSHA256 = digestBytes(data)
	return nil
}

// Pick the manifest using logical entry kinds, so Windows' link emulation
// cannot make an archive link look like an embedded manifest or directory.
func directArchiveRoot(x *extractor, stage string) (int, error) {
	if manifest, exists := x.entries["cpx.toml"]; exists {
		if manifest.Kind != fileEntry {
			return 0, fmt.Errorf("embedded cpx.toml must be a regular archive member")
		}
		return 0, nil
	}
	var root string
	for name := range x.entries {
		first, _, _ := strings.Cut(name, "/")
		if root != "" && root != first {
			return 0, fmt.Errorf("direct archive requires cpx.toml at its root or in its only top-level directory")
		}
		root = first
	}
	if x.entries[root].Kind != directoryEntry || x.entries[root+"/cpx.toml"].Kind != fileEntry {
		return 0, fmt.Errorf("direct archive requires a regular embedded cpx.toml or a workspace port")
	}
	prefix := root + "/"
	relative := make(tree, len(x.entries)-1)
	for name, entry := range x.entries {
		if name == root {
			continue
		}
		name = strings.TrimPrefix(name, prefix)
		if entry.Kind == hardlinkEntry {
			target, ok := strings.CutPrefix(entry.Target, prefix)
			if !ok {
				return 0, fmt.Errorf("archive hard link %q leaves the selected package directory", name)
			}
			entry.Target = target
		}
		relative[name] = entry
	}
	inner := filepath.Join(stage, "direct-root")
	if err := platform.Rename(x.path(root), inner); err != nil {
		return 0, err
	}
	if err := os.Remove(x.directory); err != nil {
		return 0, err
	}
	if err := platform.Rename(inner, x.directory); err != nil {
		return 0, err
	}
	x.entries = relative
	return 1, nil
}
