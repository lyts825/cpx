package resolve

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"cpx/internal/model"
	"cpx/internal/registry"
)

type dependencyMutation struct {
	specs []string
	opt   DependencyOptions
}

type manifestEdit struct {
	path          string
	before, after []byte
}

func declaredDependencyNames(manifest *model.Manifest) map[string]string {
	names := make(map[string]string, len(manifest.Dependencies))
	for name := range manifest.Dependencies {
		names[strings.ToLower(name)] = name
	}
	return names
}

func editDependency(root string, rootData []byte, store *registry.Store, mutation dependencyMutation, action projectAction) (*manifestEdit, error) {
	edit, err := selectManifest(root, rootData, mutation.opt.Package)
	if err != nil {
		return nil, err
	}
	if action == removeDependency {
		edit.after, err = removeManifestDependencies(edit.before, mutation.specs)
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
	edit.after, err = addManifestDependencies(edit.before, store, specs, mutation.opt)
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

func (e *manifestEdit) rootData(before []byte) []byte {
	if e != nil && e.path == "cpx.toml" {
		return e.after
	}
	return before
}

func (e *manifestEdit) checkUnchanged(root string) error {
	if e == nil || e.path == "cpx.toml" {
		return nil
	}
	path, err := checkedEditPath(root, e.path)
	if err != nil {
		return err
	}
	data, err := readOptional(path)
	if err != nil {
		return err
	}
	if !equalContent(data, e.before) {
		return errWorkspaceChanged
	}
	return nil
}
