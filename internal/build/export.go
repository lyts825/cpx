package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"cpx/internal/platform"
	"cpx/internal/sbom"
)

const (
	installOwner = ".cpx-install.json"
	exportOwner  = ".cpx-export-output"
)

type exportView struct {
	mu       sync.RWMutex
	closed   bool
	root     string
	snapshot *exportSnapshot
	verified []productFile
}

func (view *exportView) close() {
	view.mu.Lock()
	defer view.mu.Unlock()
	view.closed = true
}

type installFile struct {
	Path   string      `json:"path"`
	SHA256 string      `json:"sha256"`
	Mode   os.FileMode `json:"mode"`
}

type installOwnerFile struct {
	Format int           `json:"format"`
	Files  []installFile `json:"files"`
}

// ExportContext returns an immutable, relocatable cpx installation prefix for
// a build requested with Options.Export. The build lease must remain open.
func ExportContext(ctx context.Context, products []Product, base string) (prefix string, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(products) == 0 || products[0].install == nil {
		return "", fmt.Errorf("export requires products built with export enabled")
	}
	view := products[0].install
	for _, product := range products {
		if product.install != view {
			return "", fmt.Errorf("export products must come from the same build view")
		}
	}
	view.mu.RLock()
	defer view.mu.RUnlock()
	if view.closed {
		return "", fmt.Errorf("the export build view lease has been released")
	}
	base, err := view.snapshot.destination(base)
	if err != nil {
		return "", err
	}
	return publishInstallContext(ctx, base, func(stage string) error {
		if err := verifyProductTree(ctx, view.root, view.verified); err != nil {
			return fmt.Errorf("verified export view changed before installation: %w", err)
		}
		return stageInstallation(ctx, stage, view)
	})
}

func publishInstallContext(ctx context.Context, base string, stageInstall func(string) error) (_ string, resultErr error) {
	parent := filepath.Dir(base)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	key := ".cpx-export-" + digest(strings.ToLower(filepath.Base(base)))[:20]
	unlock, err := platform.LeaseFile(ctx, filepath.Join(parent, key+".lock"), platform.ExclusiveLease)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, unlock()) }()
	if _, err := checkExportBase(base); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(parent, key+"-stage-")
	if err != nil {
		return "", err
	}
	defer func() { _ = platform.RemoveAll(stage) }()
	if err := os.Chmod(stage, 0o755); err != nil {
		return "", err
	}
	if err := stageInstall(stage); err != nil {
		return "", err
	}
	name, err := verifyInstallGeneration(ctx, stage)
	if err != nil {
		return "", err
	}
	prefix := filepath.Join(base, name)
	owned, err := checkExportBase(base)
	if err != nil {
		return "", err
	}
	if !owned {
		if err := makeBuildDirectory(base); err != nil {
			return "", err
		}
		if _, err := platform.CreateFile(filepath.Join(base, exportOwner), []byte("cpx-export-v1\n"), exportMetadataMode()); err != nil {
			return "", err
		}
	}
	if exists, err := platform.DirectoryExists(prefix); err != nil {
		return "", err
	} else if exists {
		sum, err := verifyInstallGeneration(ctx, prefix)
		if err != nil {
			return "", err
		}
		if sum != name {
			return "", fmt.Errorf("export generation %q does not match its content digest", prefix)
		}
		return prefix, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := platform.PublishNewDirectory(stage, prefix); err != nil {
		return "", err
	}
	return prefix, nil
}

func (s *exportSnapshot) destination(prefix string) (string, error) {
	if prefix == "" {
		return "", fmt.Errorf("export output prefix is empty")
	}
	abs, err := filepath.Abs(prefix)
	if err != nil {
		return "", err
	}
	if filepath.Dir(abs) == abs || strings.HasPrefix(strings.ToLower(filepath.Base(abs)), ".cpx-export-") {
		return "", fmt.Errorf("invalid export output prefix %q", prefix)
	}
	if _, err := platform.DirectoryExists(abs); err != nil {
		return "", err
	}
	abs, err = resolveExportPath(abs)
	if err != nil {
		return "", err
	}
	var managedExport bool
	for _, dir := range unique(s.protected) {
		root, err := resolveExportPath(dir)
		if err != nil {
			return "", err
		}
		if dir == s.opt.Root {
			managedExport = exportWithin(filepath.Join(root, ".cpx", "export"), abs)
		}
		if exportWithin(abs, root) || (!managedExport && exportWithin(filepath.Join(root, ".cpx"), abs)) || exportWithin(filepath.Join(root, ".git"), abs) {
			return "", fmt.Errorf("export prefix %q would replace a source directory or enter its managed state", prefix)
		}
	}
	protectedTrees := []string{s.opt.CacheDir, s.opt.Tools.Root}
	for _, tree := range s.headerTrees {
		// Header discovery ignores the workspace state directory.
		if !managedExport || filepath.Clean(tree.directory) != s.opt.Root {
			protectedTrees = append(protectedTrees, tree.directory)
		}
	}
	for _, dir := range unique(protectedTrees) {
		if dir == "" {
			continue
		}
		root, err := resolveExportPath(dir)
		if err != nil {
			return "", err
		}
		if exportWithin(abs, root) || exportWithin(root, abs) {
			return "", fmt.Errorf("export prefix %q overlaps a public include, cache or toolchain directory", prefix)
		}
	}
	return abs, nil
}

func resolveExportPath(name string) (string, error) {
	var suffix []string
	for {
		if _, err := os.Lstat(name); err == nil {
			base, err := platform.CanonicalPath(name)
			if err != nil {
				return "", err
			}
			return filepath.Join(append([]string{base}, suffix...)...), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(name)
		if parent == name {
			return "", fmt.Errorf("could not resolve export path %q", name)
		}
		suffix = append([]string{filepath.Base(name)}, suffix...)
		name = parent
	}
}

func checkExportBase(base string) (bool, error) {
	exists, err := platform.DirectoryExists(base)
	if err != nil || !exists {
		return false, err
	}
	entries, err := os.ReadDir(base)
	if err != nil || len(entries) == 0 {
		return false, err
	}
	data, err := readInstallRecord(filepath.Join(base, exportOwner), 128)
	if err != nil || string(data) != "cpx-export-v1\n" {
		return false, fmt.Errorf("nonempty export output directory %q is not owned by cpx", base)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == exportOwner {
			continue
		}
		if !entry.IsDir() || !exportDigestName(name) {
			return false, fmt.Errorf("export output directory %q contains an unowned entry %q", base, name)
		}
		marker := filepath.Join(base, name, installOwner)
		if info, err := os.Lstat(marker); err != nil || !info.Mode().IsRegular() {
			return false, fmt.Errorf("export output directory %q contains an unowned generation %q", base, name)
		}
	}
	return true, nil
}

func stageInstallation(ctx context.Context, stage string, view *exportView) error {
	owner := installOwnerFile{Format: 1, Files: make([]installFile, 0, len(view.snapshot.installFiles))}
	for _, input := range view.snapshot.installFiles {
		if err := ctx.Err(); err != nil {
			return err
		}
		source := filepath.Join(view.root, filepath.FromSlash(input.file.path))
		dest := filepath.Join(stage, filepath.FromSlash(input.destination))
		if err := platform.AtomicWrite(dest, input.file.mode, func(out io.Writer) error {
			in, err := os.Open(source)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, in)
			return errors.Join(err, in.Close())
		}); err != nil {
			return err
		}
		owner.Files = append(owner.Files, installFile{Path: input.destination, SHA256: input.file.digest, Mode: input.file.mode})
	}
	if inventory := view.snapshot.inventory; inventory != nil {
		output := sbom.Output{Name: "cpx SDK", Purpose: "LIBRARY", Path: "share/cpx/" + sbom.Filename,
			Mode: exportMetadataMode(), ExcludedFiles: []string{installOwner}}
		for _, file := range owner.Files {
			output.Files = append(output.Files, sbom.File{Path: file.Path, SHA256: file.SHA256,
				LicenseNotice: strings.HasPrefix(file.Path, "share/licenses/")})
		}
		sum, err := inventory.Write(ctx, stage, output)
		if err != nil {
			return err
		}
		owner.Files = append(owner.Files, installFile{Path: output.Path, SHA256: sum, Mode: output.Mode})
	}
	return writeInstallOwner(stage, owner)
}

func writeInstallOwner(stage string, owner installOwnerFile) error {
	// Preserve the ownership record's directory walk order across exports.
	slices.SortFunc(owner.Files, func(a, b installFile) int {
		return slices.Compare(strings.Split(a.Path, "/"), strings.Split(b.Path, "/"))
	})
	data, err := json.MarshalIndent(owner, "", "  ")
	if err != nil {
		return err
	}
	return platform.WriteFile(filepath.Join(stage, installOwner), append(data, '\n'), exportMetadataMode())
}

func verifyInstallGeneration(ctx context.Context, prefix string) (string, error) {
	marker := filepath.Join(prefix, installOwner)
	data, err := readInstallRecord(marker, 32<<20)
	if err != nil {
		return "", fmt.Errorf("export generation %q is not owned by cpx: %w", prefix, err)
	}
	var owner installOwnerFile
	if err := json.Unmarshal(data, &owner); err != nil || owner.Format != 1 || len(owner.Files) == 0 {
		return "", fmt.Errorf("invalid cpx install ownership record in %q", prefix)
	}
	files := make([]productFile, 0, len(owner.Files)+1)
	seen := make(map[string]bool, len(owner.Files))
	for _, file := range owner.Files {
		name := strings.ToLower(file.Path)
		if !exportRelative(file.Path) || name == installOwner || seen[name] || !exportDigestName(file.SHA256) || file.Mode != file.Mode.Perm() {
			return "", fmt.Errorf("invalid cpx install ownership record entry %q", file.Path)
		}
		seen[name] = true
		files = append(files, productFile{file.Path, file.SHA256, file.Mode})
	}
	sum := sha256.Sum256(data)
	name := hex.EncodeToString(sum[:])
	files = append(files, productFile{installOwner, name, exportMetadataMode()})
	if err := verifyProductTree(ctx, prefix, files); err != nil {
		return "", fmt.Errorf("export generation %q contains changed or unowned files: %w", prefix, err)
	}
	return name, nil
}

func exportDigestName(name string) bool {
	return len(name) == 64 && strings.Trim(name, "0123456789abcdef") == ""
}

func readInstallRecord(file string, maxSize int64) ([]byte, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxSize {
		return nil, fmt.Errorf("invalid installation record %q", file)
	}
	return os.ReadFile(file)
}
