package registry

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"
)

// SourceFileReference identifies a raw file declared by an authenticated recipe.
type SourceFileReference struct {
	Path   string `toml:"path" json:"path"`
	SHA256 string `toml:"sha256" json:"sha256"`
}

// SourceFiles returns the path and original digest of each authenticated raw file.
func (recipe *Recipe) SourceFiles() []SourceFileReference {
	return slices.Clone(recipe.sourceFiles)
}

func sourceFileReferences(source model.Source) []SourceFileReference {
	var files []SourceFileReference
	for _, file := range source.Files {
		files = append(files, SourceFileReference{Path: file.Path, SHA256: strings.ToLower(file.SHA256)})
	}
	slices.SortFunc(files, func(a, b SourceFileReference) int { return cmp.Compare(a.Path, b.Path) })
	return files
}

func sourceFileTreeDigest(files []model.SourceFile) string {
	logical := make(tree, len(files))
	for _, file := range files {
		logical[file.Path] = treeEntry{Kind: fileEntry, SHA256: file.SHA256}
		for dir := path.Dir(file.Path); dir != "."; dir = path.Dir(dir) {
			if _, exists := logical[dir]; exists {
				break
			}
			logical[dir] = treeEntry{Kind: directoryEntry}
		}
	}
	return treeDigest(logical)
}

type sourceFileInput struct {
	SourceFileReference
	root, name string
}

type sourceInputs struct {
	archive  string
	files    []sourceFileInput
	plainTar bool
}

func (input sourceInputs) materialize(ctx context.Context, stage string, strip int, includes []string, archiveSHA, treeSHA string) error {
	if input.archive != "" {
		return extractSelectedArchiveFormat(ctx, input.archive, stage, strip, includes, archiveSHA, treeSHA, input.plainTar)
	}
	x := extractor{directory: filepath.Join(stage, "tree"), entries: make(tree), names: make(map[string]string)}
	if err := os.Mkdir(x.directory, 0o755); err != nil {
		return err
	}
	for _, file := range input.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := x.addSourceFile(file); err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: source file %q (SHA-256 %s): %w", file.Path, file.SHA256, err)
		}
	}
	if actual := treeDigest(x.entries); treeSHA != "" && actual != treeSHA {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: source tree SHA-256 mismatch: expected %s, got %s", treeSHA, actual)
	}
	return writeSourceTreeRecord(stage, x.entries)
}

func (x *extractor) addSourceFile(file sourceFileInput) error {
	if len(file.Path) > 1024 || strings.Count(file.Path, "/") >= 64 || !portablePath(file.Path) {
		return fmt.Errorf("unsafe raw file path %q", file.Path)
	}
	in, err := openRegular(file.root, file.name)
	if err != nil {
		return err
	}
	defer in.Close()
	size, err := sourceObjectSize(in, true)
	if err != nil {
		return err
	}
	if err := x.chargeOutput(file.Path, size); err != nil {
		return err
	}
	input := &io.LimitedReader{R: in, N: size + 1}
	if err := x.writeFile(file.Path, input, false); err != nil {
		return err
	}
	if input.N != 1 {
		return fmt.Errorf("file size changed while reading")
	}
	if actual := x.entries[file.Path].SHA256; actual != file.SHA256 {
		return fmt.Errorf("file SHA-256 mismatch: expected %s, got %s", file.SHA256, actual)
	}
	return nil
}

func extractSelectedArchive(ctx context.Context, archive, stage string, strip int, includes []string, archiveSHA, treeSHA string) error {
	return extractSelectedArchiveFormat(ctx, archive, stage, strip, includes, archiveSHA, treeSHA, false)
}

func extractSelectedArchiveFormat(ctx context.Context, archive, stage string, strip int, includes []string, archiveSHA, treeSHA string, plainTar bool) (err error) {
	if len(includes) == 0 {
		return extractArchiveWithLayout(archive, stage, strip, archiveSHA, treeSHA, plainTar, nil)
	}
	// Authenticate every archive path and link before applying the selection.
	// Changes to discarded members must still fail the raw archive digest check.
	unfiltered, err := os.MkdirTemp(stage, ".cpx-unfiltered-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, platform.RemoveAll(unfiltered)) }()
	if err := extractArchiveWithLayout(archive, unfiltered, strip, archiveSHA, "", plainTar, nil); err != nil {
		return err
	}
	logical, err := loadSourceTreeRecord(unfiltered)
	if err != nil {
		return err
	}
	patterns := make([][]string, len(includes))
	for i, pattern := range includes {
		patterns[i] = strings.Split(pattern, "/")
	}
	selected := make(tree)
	for _, name := range logical.names() {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := logical[name]
		if entry.Kind == directoryEntry {
			continue
		}
		parts := strings.Split(name, "/")
		if !slices.ContainsFunc(patterns, func(pattern []string) bool {
			return platform.MatchPathGlob(pattern, parts)
		}) {
			continue
		}
		selected[name] = entry
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if _, exists := selected[dir]; exists {
				break
			}
			selected[dir] = logical[dir]
		}
	}
	if len(selected) == 0 {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: source.include-files selected no archive files")
	}
	edit := sourceEdits{base: filepath.Join(unfiltered, "tree"), logical: selected}
	if err := edit.writeTree(stage, treeSHA); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: filter archive %s: %w", archiveSHA, err)
	}
	return nil
}

func loadSourceTreeRecord(dir string) (tree, error) {
	data, err := readRegular(dir, "tree.json")
	if err != nil {
		return nil, err
	}
	var logical tree
	err = json.Unmarshal(data, &logical)
	return logical, err
}
