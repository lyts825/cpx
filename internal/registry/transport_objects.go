package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"kaede/internal/platform"
)

// importPort 优先导入离线镜像中已展开的配方目录。目录不存在时才按索引取得压缩配方，
// 并分别核对压缩包和树摘要。
func (s *Snapshot) importPort(version Version, stage string) error {
	id := version.id(s.Name)
	if err := s.store.copyLocalRecipe(version.PortTreeSHA256, stage); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if version.PortArchiveSHA256 == "" {
		return s.store.missing(id, "recipe tree", version.PortTreeSHA256)
	}
	wire, err := s.store.portArchive(s.Name, id, version.PortArchiveSHA256, version.PortTreeSHA256)
	if err != nil {
		return err
	}
	input, err := openRegular(filepath.Dir(wire), filepath.Base(wire))
	if err != nil {
		return err
	}
	defer input.Close()
	if err := unpackSparsePort(s.store.ctx, input, stage, version.PortArchiveSHA256, version.PortTreeSHA256); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: recipe archive %s: %w", version.PortArchiveSHA256, err)
	}
	return nil
}

// copyLocalRecipe 逐级检查镜像中的配方目录后，以该目录为根复制成员，
// 避免将外层路径或目录链接带入暂存区。
func (s *Store) copyLocalRecipe(digest, stage string) error {
	if s.local == "" {
		return fs.ErrNotExist
	}
	root, err := os.OpenRoot(s.local)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Join("ports", digest)
	for _, current := range []string{"ports", name} {
		info, err := root.Lstat(current)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: invalid recipe directory %s", filepath.Join(s.local, current))
		}
	}
	localPort, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer localPort.Close()
	return copyPort(localPort.FS(), stage)
}

// portArchive 用传输摘要定位本地归档缓存，用逻辑树摘要定位仓库路径。两者含义不同，
// 取回后仍需验证原始压缩字节。
func (s *Store) portArchive(registry, owner, digest, treeDigest string) (string, error) {
	const family, kind, archiveName = "port-archives", "recipe archive", "archive"
	dest := filepath.Join(s.cache, family, digest)
	archive := filepath.Join(dest, archiveName)
	verify := func(dir string) error {
		file, err := openRegular(dir, archiveName)
		if err != nil {
			return err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if info.Size() > maxSparsePortInput {
			return fmt.Errorf("recipe archive exceeds %d bytes", int64(maxSparsePortInput))
		}
		actual, _, err := hashSourceArchive(file)
		if err == nil && actual != digest {
			err = fmt.Errorf("recipe archive SHA-256 mismatch: expected %s, got %s", digest, actual)
		}
		return err
	}
	if exists, err := verifyObject(dest, verify); exists || err != nil {
		return archive, err
	}
	path := sparsePortPath(treeDigest)
	err := publishWithCleanupContext(s.ctx, dest, verify, func(stage string) error {
		return s.fetchBlob(registry, family, owner, kind, digest, path, []string{path}, nil, maxSparsePortInput, false, filepath.Join(stage, archiveName))
	}, platform.RemoveAll)
	return archive, err
}

// fetchBlob 在接收对象的发布租约内获取数据。先尝试目录或已导入 ZIP 的各类本地路径，
// 只有本地缺失且策略允许时才访问仓库和去重后的上游候选地址。
func (s *Store) fetchBlob(registry, family, owner, kind, digest, path string, local, upstream []string, limit int64, allowEmpty bool, destination string) error {
	request := FetchRequest{URLs: local, SHA256: digest, MaxBytes: limit, AllowEmpty: allowEmpty, Label: owner + " " + kind}
	if s.local != "" {
		var transport ObjectTransport = directoryTransport{root: s.local}
		if _, err := transport.Fetch(s.ctx, request, destination); !errors.Is(err, ErrDownloadNotFound) {
			return err
		}
	}
	if s.transport == nil || !s.policy.Fetch {
		return s.missing(owner, kind, digest)
	}
	endpoint, err := s.endpoint(registry, path)
	if err != nil {
		return err
	}
	request.URLs = nil
	if endpoint != "" {
		request.URLs = append(request.URLs, endpoint)
	}
	for _, original := range upstream {
		if rewritten := s.config.RewriteURL(original); !slices.Contains(request.URLs, rewritten) {
			request.URLs = append(request.URLs, rewritten)
		}
	}
	if len(request.URLs) == 0 {
		return s.missing(owner, kind, digest)
	}
	// 按对象族与摘要隔离续传数据。发布暂存区可能在重试间重建，未完成的前缀需要独立存放。
	partialDir := filepath.Join(s.cache, "downloads", family, digest)
	request.PartialPath = filepath.Join(partialDir, "body.part")
	defer os.Remove(partialDir) // 仅删除空目录，保留仍可续传的文件。
	_, err = s.transport.Fetch(s.ctx, request, destination)
	if errors.Is(err, ErrDownloadNotFound) {
		return s.missing(owner, kind, digest)
	}
	return err
}
