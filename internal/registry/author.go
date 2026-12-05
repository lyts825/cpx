package registry

import (
	"archive/zip"
	"context"
	"encoding/json"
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
	archive, recipe string
	patchedTree     string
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
	var draft struct{ Source model.Source }
	if err := toml.Unmarshal(manifest, &draft); err != nil {
		return preparedPort{}, fmt.Errorf("MANIFEST_INVALID: port.toml: %w", err)
	}
	sourceDraft := draft.Source
	if sourceDraft.Kind != "" && sourceDraft.Kind != "archive" || sourceDraft.StripComponents < 0 || sourceDraft.StripComponents > 1 {
		return preparedPort{}, fmt.Errorf("MANIFEST_INVALID: source must be an archive with strip-components 0 or 1")
	}
	archive := filepath.Join(work, "archive")
	if err := stageArchive(ctx, source, archive, sourceDraft.StripComponents); err != nil {
		return preparedPort{}, err
	}
	archiveFile, err := os.Open(archive)
	if err != nil {
		return preparedPort{}, err
	}
	hash, _, err := hashSourceArchive(archiveFile)
	if err := errors.Join(err, archiveFile.Close()); err != nil {
		return preparedPort{}, err
	}
	logical, err := inspectArchive(archive, work, sourceDraft.StripComponents, hash, "")
	if err != nil {
		return preparedPort{}, err
	}
	patchNames, patches, err := authorPatches(recipe, sourceDraft.Patches)
	if err != nil {
		return preparedPort{}, err
	}
	sourceTree := treeDigest(logical)
	patchedTree, err := computePatchedTree(filepath.Join(work, "tree"), logical, patches)
	if err != nil {
		return preparedPort{}, err
	}
	actual := model.Source{Kind: "archive", SHA256: hash, TreeSHA256: sourceTree, PatchedTreeSHA256: patchedTree,
		Patches: patchNames, StripComponents: sourceDraft.StripComponents}
	manifest, err = authorManifest(manifest, sourceDraft, actual)
	if err != nil {
		return preparedPort{}, err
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
	version := Version{Name: port.Port.Name, Version: port.Port.Version, Revision: port.Port.Revision,
		ArchiveSHA256: hash, SourceTreeSHA256: sourceTree, PortTreeSHA256: treeDigest(entries)}
	return preparedPort{Version: version, archive: archive, recipe: recipe, patchedTree: patchedTree}, nil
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
	fields["kind"], fields["sha256"], fields["tree-sha256"] = source.Kind, source.SHA256, source.TreeSHA256
	if len(source.Patches) != 0 {
		fields["patches"], fields["patched-tree-sha256"] = source.Patches, source.PatchedTreeSHA256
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

func inspectArchive(archive, work string, strip int, archiveSHA, treeSHA string) (tree, error) {
	if err := extractArchive(archive, work, strip, archiveSHA, treeSHA); err != nil {
		return nil, err
	}
	data, err := readRegular(work, "tree.json")
	if err != nil {
		return nil, err
	}
	var logical tree
	err = json.Unmarshal(data, &logical)
	return logical, err
}

func computePatchedTree(base string, logical tree, patches []verifiedPatch) (string, error) {
	if len(patches) == 0 {
		return "", nil
	}
	editor := sourceEdits{base: base, logical: logical, changed: make(map[string][]byte), names: make(map[string]string, len(logical))}
	for name := range logical {
		editor.names[foldPath(name)] = name
	}
	for _, patch := range patches {
		if err := editor.apply(patch.data); err != nil {
			return "", fmt.Errorf("ARTIFACT_UNTRUSTED: apply %s: %w", patch.name, err)
		}
	}
	if _, err := logical.resolveLinks(); err != nil {
		return "", err
	}
	return treeDigest(logical), nil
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
