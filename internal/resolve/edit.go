package resolve

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"cpx/internal/model"
	"cpx/internal/registry"
	"github.com/Masterminds/semver/v3"
)

type dependencyMutation struct {
	migration *migrationRequest
	specs     []string
	opt       DependencyOptions
}

type manifestEdit struct {
	path          string
	before, after []byte
	automatic     map[string]bool
	dev           bool
	others        map[string]*manifestEdit
}

// DependencyNames maps case-folded dependency keys to their declared spelling.
func DependencyNames(dependencies map[string]model.Dependency) map[string]string {
	names := make(map[string]string, len(dependencies))
	for name := range dependencies {
		names[strings.ToLower(name)] = name
	}
	return names
}

func dependencyGroup(manifest *model.Manifest, dev bool) map[string]model.Dependency {
	if dev {
		return manifest.DevDependencies
	}
	return manifest.Dependencies
}

func dependencyTable(dev bool) string {
	if dev {
		return "dev-dependencies"
	}
	return "dependencies"
}

func editDependency(root string, rootData []byte, overrides map[string]model.Dependency, store *registry.Store, mutation dependencyMutation, action projectAction) (*manifestEdit, error) {
	edit, err := selectManifest(root, rootData, mutation.opt.Package)
	if err != nil {
		return nil, err
	}
	if action == removeDependency {
		edit.after, err = removeManifestDependencyGroup(edit.before, mutation.specs, mutation.opt.Dev)
		return edit, err
	}
	specs := mutation.specs
	if mutation.opt.Path != "" && (len(specs) == 0 || len(specs) == 1 && specs[0] == "") {
		dependencyPath, err := cleanPath(filepath.Join(root, filepath.Dir(edit.path)), mutation.opt.Path)
		if err != nil {
			return nil, err
		}
		dependency, err := model.LoadManifest(dependencyPath)
		if err != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: read path dependency %s: %w", mutation.opt.Path, err)
		}
		specs = []string{dependency.Package.Name}
	}
	edit.dev = mutation.opt.Dev
	edit.after, edit.automatic, err = prepareDependencyAdd(edit.before, store, specs, mutation.opt, overrides)
	return edit, err
}

func selectManifest(root string, data []byte, packageName string) (*manifestEdit, error) {
	manifest, err := model.ParseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: %s: %w", filepath.Join(root, "cpx.toml"), err)
	}
	if manifest.Package.Name != "" && (packageName == "" || packageName == manifest.Package.Name) {
		if _, err := checkedEditPath(root, "cpx.toml"); err != nil {
			return nil, err
		}
		return &manifestEdit{path: "cpx.toml", before: data}, nil
	}
	if packageName == "" {
		return nil, fmt.Errorf("USAGE: specify --package for a virtual workspace")
	}
	if !model.ValidName(packageName) {
		return nil, fmt.Errorf("USAGE: invalid workspace package name %q", packageName)
	}
	for _, member := range manifest.Workspace.Members {
		dir, err := cleanPath(root, member)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, "cpx.toml")
		before, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q: %w", member, err)
		}
		m, err := model.ParseManifest(before)
		if err != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q: %w", member, err)
		}
		if m.Package.Name == packageName {
			name := relative(root, path)
			if _, err := checkedEditPath(root, name); err != nil {
				return nil, err
			}
			return &manifestEdit{path: name, before: before}, nil
		}
	}
	return nil, fmt.Errorf("MANIFEST_INVALID: workspace package %q is not declared", packageName)
}

func (e *manifestEdit) find(path string) *manifestEdit {
	if e == nil || e.path == path {
		return e
	}
	return e.others[path]
}

func (e *manifestEdit) all() []*manifestEdit {
	if e == nil {
		return nil
	}
	items := []*manifestEdit{e}
	for _, path := range sortedKeys(e.others) {
		items = append(items, e.others[path])
	}
	return items
}

func (e *manifestEdit) rootData(before []byte) []byte {
	if first := e.find("cpx.toml"); first != nil {
		return first.after
	}
	return before
}

func (e *manifestEdit) checkUnchanged(root string) error {
	for _, m := range e.all() {
		path, err := checkedEditPath(root, m.path)
		if err != nil {
			return err
		}
		if err := requireContent(path, m.before); err != nil {
			return err
		}
	}
	return nil
}

func (e *manifestEdit) pinSelectedVersions(w *workspace, store *registry.Store, results []resolved) error {
	manifest, err := model.ParseManifest(e.after)
	if err != nil {
		return err
	}
	memberDir, err := cleanPath(w.root, filepath.Dir(e.path))
	if err != nil {
		return err
	}
	group := dependencyGroup(manifest, e.dev)
	selected := make(map[string]*semver.Version, len(e.automatic))
	for _, result := range results {
		if result.job.root.dir != memberDir {
			continue
		}
		for _, edge := range result.state.edges[result.state.root] {
			if edge.dev != e.dev || !e.automatic[edge.alias] || edge.child.context != "target" {
				continue
			}
			candidate, err := semver.StrictNewVersion(result.nodes[edge.child].version)
			if err != nil {
				return err
			}
			// Each row prefers its highest compatible candidate. The lowest of
			// those candidates bounds the caret floor for the whole matrix.
			if previous := selected[edge.alias]; previous == nil || candidate.LessThan(previous) {
				selected[edge.alias] = candidate
			}
		}
	}
	replace := make(map[string]bool, len(e.automatic))
	entries := make([]DependencyEntry, 0, len(e.automatic))
	for _, name := range sortedKeys(e.automatic) {
		value := group[name]
		version := selected[name]
		if version == nil {
			// An optional or explicitly unlisted dependency has no solved edge.
			// Use the highest eligible version of its declared source.
			version, err = highestDeclaredVersion(w, store, memberDir, name, value)
			if err != nil {
				return err
			}
		}
		value.Version = fmt.Sprintf("^%d.%d.%d", version.Major(), version.Minor(), version.Patch())
		replace[name] = true
		entries = append(entries, DependencyEntry{Name: name, Value: value})
	}
	field := dependencyTable(e.dev)
	data, err := removeDependencyDeclarations(e.after, field, replace)
	if err != nil {
		return err
	}
	e.after, err = insertManifestDependencies(data, field, entries)
	return err
}

func highestDeclaredVersion(w *workspace, store *registry.Store, dir, name string, value model.Dependency) (*semver.Version, error) {
	value, dir, _ = w.override(name, value, dir)
	if value.Path != "" {
		path, err := cleanPath(dir, value.Path)
		if err != nil {
			return nil, err
		}
		pkg := w.locals[path]
		if pkg == nil || pkg.manifest == nil || pkg.err != nil {
			return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: %s: package %q requires path %s", dir, name, path)
		}
		return semver.StrictNewVersion(pkg.manifest.Package.Version)
	}
	snapshot, err := store.Snapshot(value.Registry, "")
	if err != nil {
		return nil, err
	}
	constraint, err := semver.NewConstraint(value.Version)
	if err != nil {
		return nil, err
	}
	var best *semver.Version
	candidates, err := snapshot.PackageVersions(name)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: package %s missing from registry %s snapshot %s", name, value.Registry, snapshot.SHA256)
	}
	for _, candidate := range candidates {
		version, err := semver.StrictNewVersion(candidate.Version)
		if err == nil && !candidate.Yanked && constraint.Check(version) && (best == nil || version.GreaterThan(best)) {
			best = version
		}
	}
	if best == nil {
		return nil, fmt.Errorf("VERSION_CONFLICT: no eligible version of %s/%s; specify a version constraint", value.Registry, name)
	}
	return best, nil
}
