package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/platform"
)

type pendingProduct struct {
	source, destination string
	mode                os.FileMode
	expectedSHA256      string
}

type productFile struct {
	path, digest string
	mode         os.FileMode
}

type stagedProduct struct {
	productFile
	source   string
	artifact *actioncache.Artifact
	data     []byte
}

func readProduct(file string) (string, os.FileMode, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return "", 0, fmt.Errorf("build output %q is not an ordinary file", file)
	}
	in, err := os.Open(file)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil {
		return "", 0, err
	}
	if !os.SameFile(info, opened) || opened.Mode() != info.Mode() {
		return "", 0, fmt.Errorf("build output %q changed while opening", file)
	}
	h := sha256.New()
	if _, err := io.Copy(h, in); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), opened.Mode().Perm(), nil
}

func viewDigest(files []productFile) string {
	// Compare path components to reproduce filepath.WalkDir's order and
	// recognize generations produced before deferred materialization.
	ordered := slices.Clone(files)
	slices.SortFunc(ordered, func(a, b productFile) int {
		return slices.Compare(strings.Split(a.path, "/"), strings.Split(b.path, "/"))
	})
	h := sha256.New()
	for _, file := range ordered {
		fmt.Fprintf(h, "%q %o %s\n", file.path, file.mode&0o111, file.digest)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func verifyProductTree(ctx context.Context, root string, files []productFile) error {
	wanted := make(map[string]productFile, len(files))
	dirs := map[string]bool{".": true}
	for _, file := range files {
		wanted[file.path] = file
		for dir := path.Dir(file.path); !dirs[dir]; dir = path.Dir(dir) {
			dirs[dir] = true
		}
	}
	err := filepath.WalkDir(root, func(file string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if entry.IsDir() && dirs[name] {
			return nil
		}
		want, ok := wanted[name]
		if !ok {
			return fmt.Errorf("unexpected build output %q", file)
		}
		digest, mode, err := readProduct(file)
		if err != nil {
			return err
		}
		if digest != want.digest || mode != want.mode {
			return fmt.Errorf("build output %q does not match the verified action", file)
		}
		delete(wanted, name)
		return nil
	})
	if err != nil {
		return err
	}
	if len(wanted) != 0 {
		return fmt.Errorf("build view %q is missing %d outputs", root, len(wanted))
	}
	return nil
}

func (b executor) collectProducts(ctx context.Context, root string, pending []pendingProduct) ([]stagedProduct, error) {
	files := make([]stagedProduct, 0, len(pending))
	for _, product := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name, err := filepath.Rel(root, product.destination)
		if err != nil || !filepath.IsLocal(name) {
			return nil, fmt.Errorf("invalid build product path %q", product.destination)
		}
		file := stagedProduct{productFile: productFile{path: filepath.ToSlash(name)}, source: product.source}
		if artifact := b.artifact(product.source); artifact != nil {
			file.artifact = artifact
			file.digest = strings.TrimPrefix(artifact.Digest(), "sha256:")
			file.mode = artifact.Mode().Perm()
		} else {
			file.digest, file.mode, err = readProduct(product.source)
			if err != nil {
				return nil, err
			}
		}
		if product.mode != 0 {
			file.mode = product.mode
		}
		if product.expectedSHA256 != "" && file.digest != product.expectedSHA256 {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: prebuilt asset %q changed before publication", product.source)
		}
		files = append(files, file)
	}
	return files, nil
}

func stageProducts(ctx context.Context, dir string, products []stagedProduct) error {
	if err := makeBuildDirectory(dir); err != nil {
		return err
	}
	for _, product := range products {
		if err := ctx.Err(); err != nil {
			return err
		}
		destination := filepath.Join(dir, filepath.FromSlash(product.path))
		if product.data != nil {
			if err := platform.WriteFile(destination, product.data, product.mode); err != nil {
				return err
			}
		} else if product.artifact != nil {
			if err := product.artifact.Materialize(ctx, destination); err != nil {
				return err
			}
		} else if destination != product.source {
			if err := copyBuildProduct(product.source, destination, product.mode); err != nil {
				return err
			}
		}
	}
	return nil
}
