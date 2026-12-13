package bundle

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"cpx/internal/build"
	"cpx/internal/model"
	platformfs "cpx/internal/platform"
)

type bundleAssetSource struct {
	root *os.Root
	name string
	info fs.FileInfo
}

func (a *bundleAssetSource) open() (*os.File, error) {
	info, err := platformfs.AssetPathInfo(a.root, a.name, false)
	if err != nil {
		return nil, err
	}
	file, err := a.root.Open(a.name)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || a.info != nil && !os.SameFile(a.info, opened) {
		file.Close()
		return nil, fmt.Errorf("bundle asset %q changed while opening", a.name)
	}
	return file, nil
}

func (c *closure) collectAssets(ctx context.Context, assets []build.BundleAsset, roots map[string]*os.Root) error {
	for _, asset := range assets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := asset.Validate(); err != nil {
			return err
		}
		root := roots[asset.Directory]
		if root == nil {
			var err error
			root, err = openAssetRoot(asset.Directory)
			if err != nil {
				return err
			}
			roots[asset.Directory] = root
		}
		sources, prefix, err := platformfs.AssetMatches(ctx, root, asset.From)
		if err != nil {
			return fmt.Errorf("bundle assets %q in %s: %w", asset.From, asset.Directory, err)
		}
		for _, source := range sources {
			if err := ctx.Err(); err != nil {
				return err
			}
			dest := source
			if asset.To != "" {
				dest = asset.To
				if strings.HasSuffix(dest, "/") {
					suffix := source
					if prefix != "." {
						suffix = strings.TrimPrefix(source, prefix+"/")
					}
					dest = path.Join(dest, suffix)
				}
			}
			if err := c.addAsset(root, source, dest); err != nil {
				return err
			}
		}
	}
	return nil
}

func openAssetRoot(directory string) (*os.Root, error) {
	info, err := os.Lstat(directory)
	if err != nil {
		return nil, err
	}
	if info.Mode().Type() != os.ModeDir {
		return nil, fmt.Errorf("asset package root %q must be an ordinary directory", directory)
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, fmt.Errorf("asset package root %q changed while opening", directory)
	}
	return root, nil
}

func (c *closure) addAsset(root *os.Root, source, dest string) error {
	if err := model.ValidateAssetDestination(dest); err != nil {
		return err
	}
	if c.target == windows && path.Dir(dest) == "." {
		switch strings.ToLower(path.Ext(dest)) {
		case ".dll", ".exe":
			return fmt.Errorf("bundle asset %q occupies the executable or runtime library directory", dest)
		}
	}
	input := &bundleAssetSource{root: root, name: source}
	opened, err := input.open()
	if err != nil {
		return err
	}
	defer opened.Close()
	input.info, err = opened.Stat()
	if err != nil {
		return err
	}
	filename := filepath.Join(root.Name(), filepath.FromSlash(source))
	key := c.target.key(dest)
	if previous := c.files[key]; previous != nil {
		if previous.Path == dest && previous.asset != nil && os.SameFile(previous.asset.info, input.info) {
			return nil
		}
		return fmt.Errorf("conflicting bundle name %q: %s and %s", dest, previous.source, filename)
	}
	file, err := readBundledFile(opened, filename)
	if err != nil {
		return err
	}
	file.Path, file.Kind, file.asset, file.mode = dest, "asset", input, 0o644
	c.files[key] = file
	return nil
}

func (c *closure) validateBundleDirectories() error {
	directories := make(map[string]string)
	for _, file := range c.files {
		for dir := path.Dir(file.Path); dir != "."; dir = path.Dir(dir) {
			key := c.target.key(dir)
			if existing := c.files[key]; existing != nil {
				return fmt.Errorf("bundle path %q is both a file and a directory for %q", existing.Path, file.Path)
			}
			if previous := directories[key]; previous != "" && previous != dir {
				return fmt.Errorf("bundle directories %q and %q differ only in case", previous, dir)
			}
			directories[key] = dir
		}
	}
	return nil
}
