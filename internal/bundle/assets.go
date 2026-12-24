package bundle

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"kaede/internal/build"
	"kaede/internal/model"
	platformfs "kaede/internal/platform"
)

// bundleAssetSource 保存打开的包根、根内相对路径和首次读取的文件身份，
// 复制资源时用它们重新核对来源。
type bundleAssetSource struct {
	root *os.Root
	name string
	info fs.FileInfo
}

// open 通过受限根目录打开资源，并与当前路径检查及首次登记的文件身份比较，
// 发现替换时关闭句柄并报错。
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

// collectAssets 按各包自己的根目录展开资源模式。目录型目标保留匹配前缀之后的子路径，
// 文件型目标直接改名。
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

// openAssetRoot 拒绝通过链接作为包根，打开后核实目录身份，随后同一包的各项资源共用该句柄。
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

// addAsset 核验资源的安装位置并登记输入摘要。
// 相同目标只有指向同一资源且拼写一致时才能合并。
func (c *closure) addAsset(root *os.Root, source, dest string) error {
	if err := model.ValidateAssetDestination(dest); err != nil {
		return err
	}
	// Windows 将入口和动态库置于分发根目录，资源不能以可执行文件或 DLL 的名称占用该位置。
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

// validateBundleDirectories 反向枚举每个文件的所有父目录，
// 在写出前发现文件与目录同名或目录仅大小写不同的冲突。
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
