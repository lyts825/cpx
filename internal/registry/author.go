package registry

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"cpx/internal/model"
	"cpx/internal/platform"
)

type Publication struct {
	Registry       string `json:"registry"`
	SnapshotSHA256 string `json:"snapshot-sha256"`
	Version
	PatchedTreeSHA256 string `json:"patched-tree-sha256,omitempty"`
}

type preparedPort struct {
	Version
	summary     CatalogSummary
	recipe      string
	objects     []preparedSourceObject
	patchedTree string
	artifacts   []PackArtifact
}

type preparedSourceObject struct {
	path, digest string
	raw          bool
}

// Publish adds an immutable port revision to an offline directory mirror. It
// processes the author's recipe and sources separately from the mirror, then
// publishes the current index only after all referenced objects and history.
func Publish(ctx context.Context, mirror, registryName, recipeDir, source string) (_ Publication, err error) {
	if !isRegistryName(registryName) {
		return Publication{}, fmt.Errorf("USAGE: invalid registry name %q", registryName)
	}
	if mirror == "" || recipeDir == "" || source == "" {
		return Publication{}, fmt.Errorf("USAGE: publishing requires a mirror, recipe directory and source")
	}
	work, err := os.MkdirTemp("", "cpx-registry-prepare-")
	if err != nil {
		return Publication{}, err
	}
	defer func() { err = errors.Join(err, platform.RemoveAll(work)) }()
	if err := checkAuthorPaths(work, mirror, recipeDir, source); err != nil {
		return Publication{}, err
	}
	prepared, err := preparePort(ctx, work, recipeDir, source)
	if err != nil {
		return Publication{}, err
	}
	digest, err := publishPreparedPort(ctx, mirror, registryName, prepared)
	if err != nil {
		return Publication{}, err
	}
	return Publication{Registry: registryName, SnapshotSHA256: digest, Version: prepared.Version, PatchedTreeSHA256: prepared.patchedTree}, nil
}

func preparePort(ctx context.Context, work, recipeDir, source string) (preparedPort, error) {
	return prepareAuthorPort(ctx, work, recipeDir, source, nil)
}

type authorPortDraft struct {
	Source    *model.Source            `toml:"source"`
	Build     model.Build              `toml:"build"`
	Port      model.Port               `toml:"port"`
	Artifacts []model.PrebuiltArtifact `toml:"artifacts"`
}

func prepareAuthorPort(ctx context.Context, work, recipeDir, source string, pack *sparsePack) (preparedPort, error) {
	portRoot, err := os.OpenRoot(recipeDir)
	if err != nil {
		return preparedPort{}, err
	}
	defer portRoot.Close()
	recipe := filepath.Join(work, "port")
	if err := os.Mkdir(recipe, 0o755); err != nil {
		return preparedPort{}, err
	}
	if err := copyPort(portRoot.FS(), recipe); err != nil {
		return preparedPort{}, err
	}
	manifest, err := boundedPatchFile(recipe, "port.toml", 1<<20)
	if err != nil {
		return preparedPort{}, err
	}
	var draft authorPortDraft
	if err := toml.Unmarshal(manifest, &draft); err != nil {
		return preparedPort{}, fmt.Errorf("MANIFEST_INVALID: port.toml: %w", err)
	}
	var prepared preparedPort
	if pack == nil && (draft.Build.Driver == "prebuilt" || len(draft.Artifacts) != 0) {
		return preparedPort{}, fmt.Errorf("USAGE: publish prebuilt recipes with cpx registry pack")
	}
	if pack != nil && (draft.Build.Driver == "prebuilt" || len(draft.Artifacts) != 0) {
		if draft.Build.Driver == "native" && pack.key == nil {
			return preparedPort{}, fmt.Errorf("USAGE: native artifact variants require a signed sparse registry")
		}
		manifest, prepared.artifacts, prepared.objects, err = pack.prepareArtifacts(ctx, work, manifest, draft)
		if err != nil {
			return preparedPort{}, err
		}
	} else if pack != nil && pack.options.ArtifactsDir != "" {
		return preparedPort{}, fmt.Errorf("USAGE: --artifacts-dir requires [[artifacts]] in the recipe")
	}
	if pack == nil || draft.Build.Driver != "prebuilt" || draft.Source != nil || source != "" {
		var verifyLicense func(*sourceEdits) error
		if pack != nil {
			verifyLicense = func(edit *sourceEdits) error { return verifyAuthorLicense(edit, draft.Port.LicenseFile) }
		}
		manifest, err = prepareAuthorSource(ctx, work, recipe, source, manifest, draft.Source, verifyLicense, &prepared)
		if err != nil {
			return preparedPort{}, err
		}
	} else {
		prepared.SourceKind = "prebuilt"
	}
	port, err := model.ParsePort(manifest)
	if err != nil {
		return preparedPort{}, fmt.Errorf("MANIFEST_INVALID: port.toml: %w", err)
	}
	if err := os.WriteFile(filepath.Join(recipe, "port.toml"), manifest, 0o644); err != nil {
		return preparedPort{}, err
	}
	entries, err := scanTree(recipe, false, false)
	if err != nil {
		return preparedPort{}, err
	}
	if _, _, err := recipeOverlay(entries, port.Source.PatchedTreeSHA256, len(port.Source.Patches)); err != nil {
		return preparedPort{}, err
	}
	prepared.Name, prepared.Version.Version, prepared.Revision = port.Port.Name, port.Port.Version, port.Port.Revision
	if pack != nil {
		prepared.summary = summarizePort(port)
	}
	prepared.PortTreeSHA256 = treeDigest(entries)
	prepared.recipe = recipe
	return prepared, nil
}

func prepareAuthorSource(ctx context.Context, work, recipe, source string, manifest []byte, draft *model.Source, verifyLicense func(*sourceEdits) error, prepared *preparedPort) ([]byte, error) {
	if source == "" {
		return nil, fmt.Errorf("USAGE: packing this recipe requires --source")
	}
	var sourceDraft model.Source
	if draft != nil {
		sourceDraft = *draft
	}
	if err := model.ValidateSourceDraft(sourceDraft); err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	actual, objects, logical, err := preparePortSource(ctx, work, source, sourceDraft)
	if err != nil {
		return nil, err
	}
	patchNames, patches, err := authorPatches(recipe, sourceDraft.Patches)
	if err != nil {
		return nil, err
	}
	entries, err := scanTree(recipe, false, false)
	if err != nil {
		return nil, err
	}
	overlay, err := collectRecipeOverlay(entries)
	if err != nil {
		return nil, err
	}
	patchedTree, err := inspectPatchedTree(filepath.Join(work, "tree"), logical, recipe, overlay, patches, verifyLicense)
	if err != nil {
		return nil, err
	}
	actual.PatchedTreeSHA256, actual.Patches = patchedTree, patchNames
	if actual.Kind == "files" {
		prepared.SourceKind = "files"
	}
	prepared.ArchiveSHA256, prepared.SourceTreeSHA256 = actual.SHA256, actual.TreeSHA256
	prepared.patchedTree = patchedTree
	prepared.objects = append(prepared.objects, objects...)
	return authorManifest(manifest, sourceDraft, actual)
}

func preparePortSource(ctx context.Context, work, source string, actual model.Source) (model.Source, []preparedSourceObject, tree, error) {
	var inputs sourceInputs
	var objects []preparedSourceObject
	if actual.Kind == "files" {
		info, err := os.Lstat(source)
		if err != nil {
			return model.Source{}, nil, nil, err
		}
		if !info.IsDir() {
			return model.Source{}, nil, nil, fmt.Errorf("MANIFEST_INVALID: source.kind files requires a source directory")
		}
		seen := make(map[string]bool)
		for _, file := range sourceFileReferences(actual) {
			name := filepath.FromSlash(file.Path)
			inputs.files = append(inputs.files, sourceFileInput{SourceFileReference: file, root: source, name: name})
			if !seen[file.SHA256] {
				objects = append(objects, preparedSourceObject{path: filepath.Join(work, "tree", name), digest: file.SHA256, raw: true})
				seen[file.SHA256] = true
			}
		}
	} else {
		actual.Kind = "archive"
		inputs.archive = filepath.Join(work, "archive")
		if err := stageArchive(ctx, source, inputs.archive, actual.StripComponents); err != nil {
			return model.Source{}, nil, nil, err
		}
		archive, err := os.Open(inputs.archive)
		if err != nil {
			return model.Source{}, nil, nil, err
		}
		sum, _, err := hashSourceArchive(archive)
		if err := errors.Join(err, archive.Close()); err != nil {
			return model.Source{}, nil, nil, err
		}
		if actual.SHA256 != "" && !strings.EqualFold(actual.SHA256, sum) {
			return model.Source{}, nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: source.sha256 expected %s, got %s", actual.SHA256, sum)
		}
		actual.SHA256 = sum
		objects = append(objects, preparedSourceObject{path: inputs.archive, digest: sum})
	}
	if err := inputs.materialize(ctx, work, actual.StripComponents, actual.IncludeFiles, actual.SHA256, ""); err != nil {
		return model.Source{}, nil, nil, err
	}
	logical, err := loadSourceTreeRecord(work)
	if err != nil {
		return model.Source{}, nil, nil, err
	}
	actual.TreeSHA256 = treeDigest(logical)
	return actual, objects, logical, nil
}

func authorManifest(data []byte, draft, source model.Source) ([]byte, error) {
	pins := []struct{ field, prior, actual string }{
		{"sha256", draft.SHA256, source.SHA256},
		{"tree-sha256", draft.TreeSHA256, source.TreeSHA256},
		{"patched-tree-sha256", draft.PatchedTreeSHA256, source.PatchedTreeSHA256},
	}
	for _, pin := range pins {
		if pin.prior != "" && !strings.EqualFold(pin.prior, pin.actual) {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: source.%s expected %s, got %s", pin.field, pin.prior, pin.actual)
		}
	}
	if draft.Kind == source.Kind && draft.SHA256 == source.SHA256 && draft.TreeSHA256 == source.TreeSHA256 &&
		draft.PatchedTreeSHA256 == source.PatchedTreeSHA256 && slices.Equal(draft.Patches, source.Patches) {
		return data, nil
	}
	var document map[string]any
	if err := toml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	fields, _ := document["source"].(map[string]any)
	if fields == nil {
		fields = make(map[string]any)
		document["source"] = fields
	}
	fields["kind"], fields["tree-sha256"] = source.Kind, source.TreeSHA256
	if source.SHA256 != "" {
		fields["sha256"] = source.SHA256
	}
	if len(source.Patches) != 0 {
		fields["patches"] = source.Patches
	}
	if source.PatchedTreeSHA256 != "" {
		fields["patched-tree-sha256"] = source.PatchedTreeSHA256
	}
	return toml.Marshal(document)
}

func authorPatches(recipe string, names []string) ([]string, []verifiedPatch, error) {
	if len(names) > maxPatchSeries {
		return nil, nil, fmt.Errorf("source requires more than %d patches", maxPatchSeries)
	}
	var digests []string
	var patches []verifiedPatch
	remaining := int64(maxPatchInput)
	seen := make(map[string]bool)
	for _, name := range names {
		filename := name
		if validDigest(name) {
			filename += ".patch"
		} else if !safeComponent(name) || !strings.HasSuffix(name, ".patch") {
			return nil, nil, fmt.Errorf("MANIFEST_INVALID: invalid recipe patch %q", name)
		}
		file := filepath.Join("patches", filename)
		data, err := boundedPatchFile(recipe, file, remaining)
		if err != nil {
			return nil, nil, err
		}
		remaining -= int64(len(data))
		digest := digestBytes(data)
		if len(data) == 0 || seen[digest] {
			return nil, nil, fmt.Errorf("MANIFEST_INVALID: empty or repeated patch %s", file)
		}
		seen[digest] = true
		if validDigest(name) && name != digest {
			return nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: recipe patch %s does not match its SHA-256", file)
		}
		if canonical := digest + ".patch"; filename != canonical {
			src := filepath.Join(recipe, file)
			dst := filepath.Join(recipe, "patches", canonical)
			if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
				if err != nil {
					return nil, nil, err
				}
				return nil, nil, fmt.Errorf("duplicate normalized patch %s", canonical)
			}
			if err := os.Rename(src, dst); err != nil {
				return nil, nil, err
			}
		}
		digests = append(digests, digest)
		patches = append(patches, verifiedPatch{name: filename, data: data})
	}
	return digests, patches, nil
}

func stageArchive(ctx context.Context, source, archive string, strip int) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if strip != 0 {
			return fmt.Errorf("MANIFEST_INVALID: source directory requires strip-components = 0")
		}
		return writeDirectoryZIP(ctx, source, archive)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: source must be a regular archive or source directory")
	}
	file, err := openRegular(filepath.Dir(source), filepath.Base(source))
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := sourceArchiveSize(file); err != nil {
		return err
	}
	return copyRegular(io.LimitReader(file, maxSourceArchiveInput+1), archive, 0o644)
}

func writeDirectoryZIP(ctx context.Context, source, destination string) error {
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	file, err := os.Create(destination)
	if err != nil {
		return err
	}
	writer := zip.NewWriter(file)
	names := make(map[string]string)
	var total int64
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == ".git" || name == ".cpx" {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if err := checkPath(names, name); err != nil {
			return err
		}
		if len(names) > maxSourceArchiveEntries || len(name) > 1024 || strings.Count(name, "/") >= 64 {
			return fmt.Errorf("source directory exceeds archive path or entry limits at %q", name)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		header := &zip.FileHeader{Name: name, Method: zip.Store}
		switch {
		case entry.IsDir():
			header.SetMode(fs.ModeDir | 0o755)
			header.Name += "/"
			_, err := writer.CreateHeader(header)
			return err
		case entry.Type()&fs.ModeSymlink != 0:
			header.SetMode(fs.ModeSymlink | 0o777)
			target, err := root.Readlink(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			if _, err := linkParts(target); err != nil {
				return err
			}
			body, err := writer.CreateHeader(header)
			if err != nil {
				return err
			}
			_, err = io.WriteString(body, target)
			return err
		case entry.Type().IsRegular():
			input, err := root.Open(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			defer input.Close()
			opened, err := input.Stat()
			if err != nil {
				return err
			}
			size := opened.Size()
			if !opened.Mode().IsRegular() || !os.SameFile(info, opened) || size > maxSourceArchiveFile || size > maxSourceArchiveInput-total {
				return fmt.Errorf("invalid or oversized source file %q", name)
			}
			total += size
			header.SetMode(fileMode(treeEntry{Executable: opened.Mode().Perm()&0o111 != 0}))
			body, err := writer.CreateHeader(header)
			if err != nil {
				return err
			}
			n, err := io.Copy(body, io.LimitReader(input, size+1))
			if err == nil && n != size {
				err = fmt.Errorf("source file %q changed size while packaging", name)
			}
			return err
		default:
			return fmt.Errorf("unsupported source directory entry %q", name)
		}
	})
	return errors.Join(err, writer.Close(), file.Close())
}
