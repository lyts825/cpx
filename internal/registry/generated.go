package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"

	"kaede/internal/platform"
)

// MaterializeGeneratedTree 从内存文件集合构造确定的逻辑树并按摘要封存到 base 下。
// 返回目录、摘要和释放函数，须等所有工具完成读取后再释放。
func MaterializeGeneratedTree(ctx context.Context, base string, files map[string][]byte) (directory, digest string, release func() error, resultErr error) {
	logical := make(tree, len(files))
	names := make(map[string]string)
	for name, contents := range files {
		if err := checkPath(names, name); err != nil {
			return "", "", nil, err
		}
		if previous, ok := logical[name]; ok && previous.Kind != fileEntry {
			return "", "", nil, fmt.Errorf("generated file %q conflicts with a directory", name)
		}
		logical[name] = treeEntry{Kind: fileEntry, SHA256: digestBytes(contents)}
		// 补齐隐含的父目录并核对大小写冲突。无论映射先遍历到文件还是子目录，
		// 都要拒绝同一路径兼作两种类型。
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if err := checkPath(names, parent); err != nil {
				return "", "", nil, err
			}
			if previous, ok := logical[parent]; ok && previous.Kind != directoryEntry {
				return "", "", nil, fmt.Errorf("generated directory %q conflicts with a file", parent)
			}
			logical[parent] = treeEntry{Kind: directoryEntry}
		}
	}
	if len(logical) == 0 {
		return "", "", nil, fmt.Errorf("generated tree needs at least one file")
	}
	digest = treeDigest(logical)
	destination := filepath.Join(base, digest)
	var pins *sourcePins
	if runtime.GOOS == "windows" {
		pins = new(sourcePins)
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, pins.close())
		}
	}()
	verify := func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 只有最终路径才保留 Windows 句柄。暂存区必须允许后续重命名，因此这里只核实封存内容。
		if dir == destination {
			return verifyPinnedSource(dir, digest, pins)
		}
		return verifySource(dir, digest)
	}
	create := func(stage string) error {
		for _, name := range logical.names() {
			if err := ctx.Err(); err != nil {
				return err
			}
			file := filepath.Join(stage, "tree", filepath.FromSlash(name))
			if logical[name].Kind == directoryEntry {
				if err := os.MkdirAll(file, 0o755); err != nil {
					return err
				}
			} else if err := platform.WriteFile(file, files[name], 0o644); err != nil {
				return err
			}
		}
		record, err := json.Marshal(logical)
		if err != nil {
			return err
		}
		if err := platform.WriteFile(filepath.Join(stage, "tree.json"), record, 0o644); err != nil {
			return err
		}
		return sealSource(stage)
	}
	if err := publishWithCleanupContext(ctx, destination, verify, create, removeSourceObject); err != nil {
		return "", "", nil, err
	}
	if pins != nil && len(pins.files) == 0 {
		if err := verify(destination); err != nil {
			return "", "", nil, fmt.Errorf("ARTIFACT_UNTRUSTED: generated object %s: %w", digest, err)
		}
	}
	return filepath.Join(destination, "tree"), digest, pins.close, nil
}

// VerifyGeneratedTree 在发布构建产物前重新核实生成树，
// 确保工具看到的生成输入仍符合预期摘要和保护状态。
func VerifyGeneratedTree(ctx context.Context, directory, digest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := verifySource(filepath.Dir(directory), digest); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: generated object %s: %w", digest, err)
	}
	return nil
}
