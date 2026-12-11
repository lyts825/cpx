package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"
	"github.com/pelletier/go-toml/v2"
)

// ProjectDraft is a snapshot of the package manifest, projected recipe and
// filtered source tree. The caller owns the stage directory.
type ProjectDraft struct {
	Manifest       *model.Manifest
	Recipe, Source string
}

// ProjectOutputPath resolves the existing portion of a publication destination.
func ProjectOutputPath(output string) (string, error) {
	return canonicalMissingPath(output)
}

func StageProjectDraft(ctx context.Context, dir, stage string, shared map[string]model.Dependency) (ProjectDraft, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return ProjectDraft{}, err
	}
	defer root.Close()
	manifest, err := boundedPatchFile(dir, "cpx.toml", 1<<20)
	if err != nil {
		return ProjectDraft{}, err
	}
	m, err := model.ParseManifest(manifest)
	if err != nil {
		return ProjectDraft{}, fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	port, err := projectPort(manifest, m, shared)
	if err != nil {
		return ProjectDraft{}, fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	draft := ProjectDraft{Manifest: m, Recipe: filepath.Join(stage, "recipe"), Source: filepath.Join(stage, "source")}
	if err := os.Mkdir(draft.Recipe, 0o700); err != nil {
		return ProjectDraft{}, err
	}
	if err := os.WriteFile(filepath.Join(draft.Recipe, "port.toml"), port, 0o600); err != nil {
		return ProjectDraft{}, err
	}
	if err := os.Mkdir(draft.Source, 0o700); err != nil {
		return ProjectDraft{}, err
	}
	if err := copyProjectFiles(ctx, root, draft.Source, m.Package.Include, m.Package.Exclude, nil); err != nil {
		return ProjectDraft{}, err
	}
	return draft, nil
}

// StageConsumerTest copies only the marked target's translation units. The
// consumer gets include roots and macros from the package, as normal.
func StageConsumerTest(ctx context.Context, source, dest string, target model.Target) error {
	if len(target.Sources) == 0 {
		return fmt.Errorf("MANIFEST_INVALID: consumer test %q requires source files", target.Name)
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	return copyProjectFiles(ctx, root, dest, target.Sources, target.Exclude, func(name string) bool {
		return slices.Contains([]string{".c", ".cc", ".cpp", ".cxx", ".c++", ".C", ".m", ".mm"}, path.Ext(name))
	})
}

// StageVerificationRegistry copies a locally supplied registry into a private
// staging directory before adding the package under verification.
func StageVerificationRegistry(ctx context.Context, input, dest string) (err error) {
	if input == "" {
		return nil
	}
	info, err := os.Lstat(input)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("USAGE: package verification expects a directory registry")
	}
	release, acquired, err := platform.TryDirectoryLease(input)
	if err != nil {
		return err
	}
	if !acquired {
		return fmt.Errorf("WORKSPACE_BUSY: registry %q is in use", input)
	}
	defer func() { err = errors.Join(err, release()) }()
	root, err := os.OpenRoot(input)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return fmt.Errorf("WORKSPACE_CHANGED: registry %q changed while opening", input)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Mkdir(dest, 0o700); err != nil {
		return err
	}
	return copyPort(root.FS(), dest)
}

func projectPort(data []byte, m *model.Manifest, inherited map[string]model.Dependency) ([]byte, error) {
	if m.Package.Name == "" {
		return nil, fmt.Errorf("select a named library package")
	}
	var raw struct {
		Targets []map[string]any `toml:"targets"`
	}
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if len(raw.Targets) != len(m.Targets) {
		return nil, fmt.Errorf("package target declarations changed while decoding")
	}
	targets := make([]map[string]any, 0, len(m.Targets))
	library := false
	for i, target := range m.Targets {
		if target.Kind == "test" {
			continue
		}
		if err := validatePortableDefines(target.Name, target.PublicDefines); err != nil {
			return nil, err
		}
		for _, p := range target.Platform {
			if err := validatePortableDefines(target.Name, p.PublicDefines); err != nil {
				return nil, err
			}
		}
		targets = append(targets, raw.Targets[i])
		library = library || model.LibraryTarget(target.Kind)
	}
	if !library {
		return nil, fmt.Errorf("package %q has no library targets", m.Package.Name)
	}
	deps, err := projectDependencies(m.Dependencies, inherited)
	if err != nil {
		return nil, err
	}
	buildDeps, err := projectDependencies(m.BuildDependencies, inherited)
	if err != nil {
		return nil, err
	}
	features := maps.Clone(m.Features)
	for feature, values := range features {
		features[feature] = slices.DeleteFunc(slices.Clone(values), func(value string) bool {
			name, reference := strings.CutPrefix(value, "dep:")
			if !reference {
				name, _, reference = strings.Cut(value, "/")
			}
			_, normal := deps[name]
			_, build := buildDeps[name]
			return reference && !normal && !build
		})
	}
	pkg := m.Package
	document := struct {
		Format             int                         `toml:"format"`
		Port               model.Port                  `toml:"port"`
		Build              model.Build                 `toml:"build"`
		Targets            []map[string]any            `toml:"targets"`
		Dependencies       map[string]model.Dependency `toml:"dependencies,omitempty"`
		BuildDependencies  map[string]model.Dependency `toml:"build-dependencies,omitempty"`
		PairedDependencies map[string]string           `toml:"paired-dependencies,omitempty"`
		Features           map[string][]string         `toml:"features,omitempty"`
		MutexFeatures      [][]string                  `toml:"mutex-features,omitempty"`
		Supports           []map[string]string         `toml:"supports,omitempty"`
	}{
		Format: 1, Port: model.Port{Name: pkg.Name, Version: pkg.Version, Revision: 1,
			Edition: pkg.Edition, ABI: pkg.ABI, License: pkg.License, LicenseFile: pkg.LicenseFile,
			Description: pkg.Description, Repository: pkg.Repository},
		Build: model.Build{Driver: "native"}, Targets: targets, Dependencies: deps, BuildDependencies: buildDeps,
		PairedDependencies: m.PairedDependencies, Features: features, MutexFeatures: m.MutexFeatures, Supports: m.Supports,
	}
	return toml.Marshal(document)
}

func projectDependencies(deps, inherited map[string]model.Dependency) (map[string]model.Dependency, error) {
	result := make(map[string]model.Dependency, len(deps))
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		d := deps[name]
		if d.Workspace {
			shared, ok := inherited[name]
			if !ok {
				return nil, fmt.Errorf("dependency %q is missing from workspace.dependencies", name)
			}
			d = model.InheritDependency(d, shared)
			d.Workspace = false
		}
		if d.Path != "" && d.Version == "" {
			return nil, fmt.Errorf("dependency %q requires a version to publish a local path", name)
		}
		if d.Prefix != "" {
			return nil, fmt.Errorf("dependency %q uses a private SDK prefix", name)
		}
		d.Path = ""
		result[name] = d
	}
	return result, nil
}

func validatePortableDefines(target string, defines []string) error {
	for _, define := range defines {
		_, value, _ := strings.Cut(define, "=")
		value = strings.Trim(strings.TrimSpace(value), "\"'")
		windows := len(value) >= 3 && value[1] == ':' && (value[2] == '/' || value[2] == '\\')
		if windows || strings.HasPrefix(value, "/") || strings.HasPrefix(value, `\\`) {
			return fmt.Errorf("target %q has a public define with an absolute path", target)
		}
	}
	return nil
}

func copyProjectFiles(ctx context.Context, root *os.Root, dest string, include, exclude []string, accept func(string) bool) error {
	matches := func(patterns []string, name string) bool {
		parts := strings.Split(name, "/")
		return slices.ContainsFunc(patterns, func(pattern string) bool {
			return platform.MatchPathGlob(strings.Split(path.Clean(pattern), "/"), parts)
		})
	}
	return fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		switch strings.ToLower(path.Base(name)) {
		case ".cpx", ".git", ".hg", ".svn", "build", "dist", "cpx.toml", "cpx.lock":
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if matches(exclude, name) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() || len(include) != 0 && !matches(include, name) || accept != nil && !accept(name) {
			return nil
		}
		if !portablePath(name) || !entry.Type().IsRegular() {
			return fmt.Errorf("MANIFEST_INVALID: package file %q must be a portable regular file", name)
		}
		realName := filepath.FromSlash(name)
		in, err := root.Open(realName)
		if err != nil {
			return err
		}
		defer in.Close()
		info, err := in.Stat()
		if err != nil {
			return err
		}
		recorded, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || !os.SameFile(info, recorded) {
			return fmt.Errorf("WORKSPACE_CHANGED: %s changed during packaging", name)
		}
		outPath := filepath.Join(dest, realName)
		if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
			return err
		}
		out, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if err != nil {
			return err
		}
		copied, copyErr := io.Copy(out, contextReader{ctx, in})
		if err := errors.Join(copyErr, out.Close()); err != nil {
			return err
		}
		after, err := root.Lstat(realName)
		if err != nil || !os.SameFile(info, after) || copied != info.Size() ||
			after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
			return fmt.Errorf("WORKSPACE_CHANGED: %s changed during packaging", name)
		}
		return nil
	})
}
