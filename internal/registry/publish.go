package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/platform"
)

// indexDocument 是传统离线仓库使用的完整索引，同一个文档包含该仓库所有包的版本和修订记录。
type indexDocument struct {
	Format   int       `json:"format"`
	Name     string    `json:"name"`
	Versions []Version `json:"versions"`
}

// publishPreparedPort 在镜像目录租约内核实发布位置、版本冲突和对象完整性。
// 先保存旧索引供历史重放，再通过重命名切换当前索引。
func publishPreparedPort(ctx context.Context, mirror, name string, port preparedPort) (_ string, err error) {
	if err := os.MkdirAll(mirror, 0o755); err != nil {
		return "", err
	}
	info, err := os.Lstat(mirror)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: the mirror must be a regular directory")
	}
	mirror, err = platform.CanonicalPath(mirror)
	if err != nil {
		return "", err
	}
	release, acquired, err := platform.TryDirectoryLease(mirror)
	if err != nil {
		return "", err
	}
	if !acquired {
		return "", fmt.Errorf("WORKSPACE_BUSY: another publisher is using %s", mirror)
	}
	defer func() { err = errors.Join(err, release()) }()
	root, err := os.OpenRoot(mirror)
	if err != nil {
		return "", err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, opened) {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: mirror directory changed")
	}
	if err := rejectConflictingSparsePublication(mirror, name); err != nil {
		return "", err
	}
	indexDir := filepath.Join("registries", name)
	historyDir := filepath.Join(indexDir, "snapshots")
	for _, dir := range []string{"archives", "ports", "registries", indexDir, historyDir} {
		if err := ensureMirrorDirectory(root, dir); err != nil {
			return "", err
		}
	}
	index := filepath.Join(indexDir, "index.json")
	previous, next, err := nextMirrorIndex(mirror, name, index, historyDir, port.Version)
	if err != nil {
		return "", err
	}
	stage := ".cpx-registry-" + rand.Text()
	if err := root.Mkdir(stage, 0o700); err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, root.RemoveAll(stage)) }()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := publishMirrorObjects(root, mirror, stage, port); err != nil {
		return "", err
	}
	if bytes.Equal(previous, next) {
		return digestBytes(next), nil
	}
	// 用原始索引字节的摘要命名历史快照。已有同名快照时必须逐字节一致，不能覆盖损坏的历史依据。
	if len(previous) != 0 {
		digest := digestBytes(previous)
		file := filepath.Join(historyDir, digest+".json")
		current, err := readRegular(mirror, file)
		if errors.Is(err, fs.ErrNotExist) {
			old := filepath.Join(stage, "previous.json")
			if err := stageMirrorFile(root, old, bytes.NewReader(previous), 0o644); err != nil {
				return "", err
			}
			if err := renameMirrorPath(root, old, file); err != nil {
				return "", err
			}
		} else if err != nil || !bytes.Equal(current, previous) {
			return "", fmt.Errorf("ARTIFACT_UNTRUSTED: invalid existing historical snapshot %s", digest)
		}
	}
	pending := filepath.Join(stage, "index.json")
	if err := stageMirrorFile(root, pending, bytes.NewReader(next), 0o644); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := renameMirrorPath(root, pending, index); err != nil {
		return "", err
	}
	return digestBytes(next), nil
}

// ensureMirrorDirectory 验证已有条目为真实目录，缺失时新建并同步父目录。
// 调用方应按从父到子的顺序处理多级路径。
func ensureMirrorDirectory(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		if err := root.Mkdir(name, 0o755); err != nil {
			return err
		}
		return syncMirrorDirectory(root, filepath.Dir(name))
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: invalid mirror directory %q", name)
	}
	return nil
}

// nextMirrorIndex 对当前和历史快照检查同一修订的内容是否一致。
// 已收录的相同修订返回原始字节，只有新增修订才重编码完整索引。
func nextMirrorIndex(mirror, name, index, historyDir string, version Version) (previous, next []byte, err error) {
	parser := &Store{}
	previous, err = readRegular(mirror, index)
	var versions []Version
	switch {
	case err == nil:
		current, err := parser.parseSnapshot(name, digestBytes(previous), previous)
		if err != nil {
			return nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: current index: %w", err)
		}
		versions = current.allVersions()
	case !errors.Is(err, fs.ErrNotExist):
		return nil, nil, err
	}
	checkVersion := func(versions []Version) (bool, error) {
		for _, prior := range versions {
			if prior.Name != version.Name || prior.Version != version.Version || prior.Revision != version.Revision {
				continue
			}
			prior.Yanked = false
			if prior != version {
				return false, fmt.Errorf("VERSION_CONFLICT: %s has other content; choose a new revision", version.id(name))
			}
			return true, nil
		}
		return false, nil
	}
	exists, err := checkVersion(versions)
	if err != nil {
		return nil, nil, err
	}
	histories, err := historyNames(mirror, name)
	if err != nil {
		return nil, nil, err
	}
	for _, digest := range histories {
		data, err := readRegular(mirror, filepath.Join(historyDir, digest+".json"))
		if err != nil {
			return nil, nil, err
		}
		snapshot, err := parser.parseSnapshot(name, digest, data)
		if err != nil {
			return nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: history %s: %w", digest, err)
		}
		if _, err := checkVersion(snapshot.Versions(version.Name)); err != nil {
			return nil, nil, err
		}
	}
	if exists {
		return previous, previous, nil
	}
	versions = append(versions, version)
	slices.SortFunc(versions, compareVersions)
	next, err = json.MarshalIndent(indexDocument{Format: 1, Name: name, Versions: versions}, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return previous, append(next, '\n'), nil
}

// publishMirrorObjects 先发布全部源码对象，再检查或创建配方目录。
// 已有配方必须重新通过整树和包身份验证。
func publishMirrorObjects(root *os.Root, mirror, stage string, port preparedPort) error {
	for _, object := range port.objects {
		if err := publishMirrorSourceObject(root, mirror, stage, object); err != nil {
			return err
		}
	}
	recipe := filepath.Join("ports", port.PortTreeSHA256)
	info, err := root.Lstat(recipe)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: invalid existing recipe directory %q", recipe)
		}
		_, err := readPort(filepath.Join(mirror, recipe), port.Version)
		return err
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir := filepath.Join(stage, "recipe")
	source := os.DirFS(port.recipe)
	var directories []string
	if err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dest := filepath.Join(dir, filepath.FromSlash(name))
		if entry.IsDir() {
			directories = append(directories, dest)
			return root.Mkdir(dest, 0o755)
		}
		file, err := source.Open(name)
		if err != nil {
			return err
		}
		info, err := file.Stat()
		if err != nil {
			return errors.Join(err, file.Close())
		}
		mode := fileMode(treeEntry{Executable: info.Mode().Perm()&0o111 != 0})
		return errors.Join(stageMirrorFile(root, dest, file, mode), file.Close())
	}); err != nil {
		return err
	}
	// 从最深的子目录向上同步，确保暂存树的目录项在最终切换前都已写入。
	for _, dir := range slices.Backward(directories) {
		if err := syncMirrorDirectory(root, dir); err != nil {
			return err
		}
	}
	return renameMirrorPath(root, dir, recipe)
}

// publishMirrorSourceObject 按传统镜像的 archives 布局发布单个原始归档或逐文件来源。
func publishMirrorSourceObject(root *os.Root, mirror, stage string, object preparedSourceObject) error {
	return publishMirrorObjectAt(root, mirror, stage, object, filepath.Join("archives", object.digest))
}

// publishMirrorObjectAt 复核目标路径下的已有对象，缺失时限量复制源文件，
// 并重新读取暂存副本核对摘要后才发布。
func publishMirrorObjectAt(root *os.Root, mirror, stage string, object preparedSourceObject, target string) error {
	verify := func(name string) error {
		file, err := openRegular(mirror, name)
		if err != nil {
			return err
		}
		hash, _, err := hashSourceObject(file, object.raw)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
		if hash != object.digest {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: source object %q does not match SHA-256 %s", name, object.digest)
		}
		return nil
	}
	if err := verify(target); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	source, err := openRegular(filepath.Dir(object.path), filepath.Base(object.path))
	if err != nil {
		return err
	}
	size, err := sourceObjectSize(source, object.raw)
	if err != nil {
		return errors.Join(err, source.Close())
	}
	file := filepath.Join(stage, "source")
	if err := errors.Join(stageMirrorFile(root, file, io.LimitReader(source, size+1), 0o644), source.Close()); err != nil {
		return err
	}
	if err := verify(file); err != nil {
		return err
	}
	return renameMirrorPath(root, file, target)
}

// renameMirrorPath 在镜像根内移动已完成的暂存内容并同步目标父目录。
// 同步报错时新名称可能已经可见。
func renameMirrorPath(root *os.Root, old, target string) error {
	if err := root.Rename(old, target); err != nil {
		return err
	}
	return syncMirrorDirectory(root, filepath.Dir(target))
}

// syncMirrorDirectory 在提供目录同步的宿主上同时检查同步和关闭错误，Windows 跳过该操作。
func syncMirrorDirectory(root *os.Root, name string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// stageMirrorFile 独占创建暂存文件并写入完整内容，设置最终权限后同步并关闭，
// 合并收尾阶段的错误。
func stageMirrorFile(root *os.Root, name string, data io.Reader, mode fs.FileMode) error {
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, data); err != nil {
		return errors.Join(err, file.Close())
	}
	return errors.Join(file.Chmod(mode), file.Sync(), file.Close())
}

// checkAuthorPaths 确认工作目录和镜像不位于输入目录内部。否则准备过程可能复制自身，
// 后续修订也可能意外打包已经发布的镜像。
func checkAuthorPaths(work, mirror string, inputs ...string) error {
	canonicalWork, err := platform.CanonicalPath(work)
	if err != nil {
		return err
	}
	resolvedMirror, err := canonicalMissingPath(mirror)
	if err != nil {
		return err
	}
	for _, input := range inputs {
		if input == "" {
			continue
		}
		info, err := os.Lstat(input)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: input must not be a symbolic link: %s", input)
		}
		if !info.IsDir() {
			continue
		}
		dir, err := platform.CanonicalPath(input)
		if err != nil {
			return err
		}
		for _, destination := range []string{canonicalWork, resolvedMirror} {
			relative, err := filepath.Rel(dir, destination)
			if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				return fmt.Errorf("USAGE: registry output or staging overlaps input directory %s", input)
			}
		}
	}
	return nil
}

// canonicalMissingPath 从目标向上找到最近的已存在祖先，解析实际路径后再拼回缺失部分，
// 用于尚未创建的镜像和输出路径。
func canonicalMissingPath(name string) (string, error) {
	name, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	var suffix []string
	for {
		if _, err := os.Lstat(name); err == nil {
			parent, err := platform.CanonicalPath(name)
			return filepath.Join(append([]string{parent}, suffix...)...), err
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		dir := filepath.Dir(name)
		if dir == name {
			return "", fmt.Errorf("cannot resolve mirror path %s", name)
		}
		suffix = append([]string{filepath.Base(name)}, suffix...)
		name = dir
	}
}
