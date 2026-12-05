package resolve

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/model"
	"cpx/internal/registry"
)

const directKind = "direct"
const directPrefix = directKind + ":"

func directID(name, version string, revision int, pin registry.DirectPin) string {
	id := fmt.Sprintf("%s%s@%s#%d/%s", directPrefix, name, version, revision, pin.ArchiveSHA256)
	if pin.PortTreeSHA256 != "" {
		id += "/" + pin.PortTreeSHA256
	}
	return id
}

func (s *solver) directSource(alias string, dep model.Dependency, dir string) string {
	// The provider path distinguishes authored recipes during solving. Only
	// the artifact digests become part of the selected package's lock ID.
	source := directPrefix + dep.SHA256
	if dep.Port != "" {
		source += "/" + filepath.Clean(filepath.Join(dir, dep.Port))
	}
	if _, exists := s.directRequests[source]; !exists {
		s.directRequests[source] = registry.DirectRequest{
			Name: alias, URL: dep.URL, SHA256: dep.SHA256, Port: dep.Port, Directory: dir,
		}
	}
	return source
}

func (s *solver) directChoice(key packageKey, source, path string) (*choice, error) {
	request := s.directRequests[source]
	request.Name = key.name
	var prior *packageLock
	id := ""
	if s.pinned != nil {
		id = s.preferred[key]
		prior = s.pinned.pkg(id)
		if prior == nil || prior.Kind != directKind || prior.ArchiveSHA256 != request.SHA256 ||
			(prior.PortTreeSHA256 != "") != (request.Port != "") {
			return nil, unavailableMetadata{fmt.Errorf("LOCK_INVALID: %s has no direct dependency record matching the declared source", path)}
		}
	}
	lookup := source + "\x00" + key.name + "\x00" + id
	direct := s.directs[lookup]
	if direct == nil {
		var expected *registry.DirectPin
		if prior != nil {
			pinned := prior.directPin()
			expected = &pinned
		}
		var err error
		direct, err = s.store.ResolveDirect(request, expected)
		if err != nil {
			return nil, unavailableMetadata{fmt.Errorf("%s: %w", path, err)}
		}
		s.directs[lookup] = direct
	}
	actual := directID(key.name, direct.Version, direct.Revision, direct.Pin)
	candidate := &choice{id: actual, source: source, version: direct.Version, direct: direct, manifest: direct.Manifest}
	if prior != nil && (id != actual || prior.directPin() != direct.Pin ||
		!slices.Equal(prior.PatchSHA256, candidate.manifest.Source.Patches)) {
		return nil, unavailableMetadata{fmt.Errorf("LOCK_INVALID: %s direct package differs from the verified artifact", path)}
	}
	return candidate, nil
}

func (c *choice) dependencyDirectory() string {
	switch {
	case c.local != nil:
		return c.local.dir
	case c.direct != nil && c.direct.PortRoot != "":
		return c.direct.PortRoot
	case c.direct != nil:
		return c.direct.Dir
	case c.recipe != nil:
		return c.recipe.Directory()
	default:
		return ""
	}
}

func (c *choice) sourceObjectKey() string {
	if c.direct != nil {
		return c.id
	}
	return c.versionRecord.PortTreeSHA256
}

func (c *choice) graphManifest() *model.Manifest {
	if c.direct == nil || c.direct.PortRoot != "" {
		return c.manifest
	}
	manifest := *c.manifest
	pin := c.direct.Pin
	manifest.Source = model.Source{
		Kind: "archive", SHA256: pin.ArchiveSHA256, TreeSHA256: pin.SourceTreeSHA256, StripComponents: pin.StripComponents,
	}
	return &manifest
}

func confirmDirectPorts(results []resolved) error {
	checked := make(map[*registry.DirectPackage]bool)
	for _, result := range results {
		for _, key := range orderedPackages(result.nodes) {
			c := result.nodes[key]
			if c.direct == nil || c.direct.PortRoot == "" || checked[c.direct] {
				continue
			}
			if err := c.direct.ConfirmWorkspacePort(); err != nil {
				return fmt.Errorf("%w: %s: %v", errWorkspaceChanged, c.id, err)
			}
			checked[c.direct] = true
		}
	}
	return nil
}

func (c *choice) archiveProject() (root, owner string) {
	switch {
	case c.local != nil:
		return c.local.archiveRoot, c.local.archiveOwner
	case c.direct != nil && c.direct.PortRoot == "":
		return c.direct.Dir, "archive:" + c.direct.Pin.SourceTreeSHA256
	default:
		return "", ""
	}
}

func (s *solver) archivedPath(root, owner, dir, name string) (string, error) {
	full := filepath.Clean(filepath.Join(dir, name))
	rel, err := filepath.Rel(root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("MANIFEST_INVALID: path %q escapes the authenticated dependency archive", name)
	}
	if s.workspace.locals[full] != nil {
		return full, nil
	}
	pkg := &localPackage{id: owner + "/path:" + filepath.ToSlash(rel), dir: full, archiveRoot: root, archiveOwner: owner}
	pkg.manifest, pkg.err = readArchivedManifest(root, rel)
	s.workspace.locals[full] = pkg
	return full, nil
}

func readArchivedManifest(root, dir string) (*model.Manifest, error) {
	base, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	current := "."
	if dir != "." {
		for _, part := range strings.Split(dir, string(filepath.Separator)) {
			current = filepath.Join(current, part)
			info, err := base.Lstat(current)
			if err != nil {
				return nil, err
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("path dependency crosses a link or non-directory")
			}
		}
	}
	path := filepath.Join(current, "cpx.toml")
	info, err := base.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("authenticated dependency manifest must be a regular file")
	}
	file, err := base.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const maxManifestBytes = 16 << 20
	content, err := io.ReadAll(io.LimitReader(file, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(content) > maxManifestBytes {
		return nil, fmt.Errorf("authenticated dependency manifest exceeds %d bytes", maxManifestBytes)
	}
	m, err := model.ParseManifest(content)
	if err != nil {
		return nil, err
	}
	if len(m.Registries) != 0 || len(m.Mirrors) != 0 || len(m.Patches) != 0 || len(m.Overrides) != 0 {
		return nil, errors.New("registry configuration, patches and overrides belong to the consumer workspace")
	}
	if m.Package.Name == "" {
		return nil, errors.New("authenticated dependency manifest must declare a named package")
	}
	return m, nil
}
