package bundle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	platformfs "kaede/internal/platform"
)

// distLeaseName 是整个工作区分发目录共用的锁文件名，与各应用自己的发布锁分离。
const distLeaseName = "dist.lock"

// distributionPath 取得共享分发租约后逐级准备平台和配置目录，检测与旧版平铺布局的冲突。
func distributionPath(ctx context.Context, root, target, profile string) (_ string, release func() error, resultErr error) {
	state, err := filepath.Abs(filepath.Join(root, ".kaede"))
	if err != nil {
		return "", nil, err
	}
	if err := makeBundleDirectory(state); err != nil {
		return "", nil, err
	}
	unlock, err := platformfs.LeaseFile(ctx, filepath.Join(state, distLeaseName), platformfs.SharedLease)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, unlock())
		}
	}()
	base := state
	for _, name := range []string{"dist", target, profile} {
		base = filepath.Join(base, name)
		if err := makeBundleDirectory(base); err != nil {
			return "", nil, err
		}
	}
	if entry, err := os.Lstat(filepath.Join(base, "bundle.json")); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return "", nil, err
		}
		// 旧版用普通文件 bundle.json 标识发行根目录，新版允许存在同名的应用目录。
		if entry.Mode().Type() != os.ModeDir {
			return "", nil, fmt.Errorf("bundle profile directory %s overlaps an existing distribution; run kaede clean --dist", base)
		}
	}
	return base, unlock, nil
}

// CleanDist 尝试独占并清理本工作区的分发目录。正在发布或仍有使用者时返回 busy，
// 保留目录内容。
func CleanDist(ctx context.Context, root string) (busy bool, resultErr error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	state, err := filepath.Abs(filepath.Join(root, ".kaede"))
	if err != nil {
		return false, err
	}
	if exists, err := bundleDirectoryExists(state); err != nil || !exists {
		return false, err
	}
	// 首次发布者可能已经取得租约但尚未创建 dist，必须先试锁再判断目录是否存在。
	unlock, acquired, err := platformfs.TryLeaseFile(filepath.Join(state, distLeaseName), platformfs.ExclusiveLease)
	if err != nil || !acquired {
		return err == nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, unlock()) }()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	dist := filepath.Join(state, "dist")
	if exists, err := bundleDirectoryExists(dist); err != nil || !exists {
		return false, err
	}
	return false, platformfs.RemoveAll(dist)
}

// makeBundleDirectory 创建单级分发目录，路径已存在时仍需确认它是普通目录。
func makeBundleDirectory(name string) error {
	if err := os.Mkdir(name, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if exists, err := bundleDirectoryExists(name); err != nil || !exists {
		if err != nil {
			return err
		}
		return &os.PathError{Op: "stat bundle directory", Path: name, Err: os.ErrNotExist}
	}
	return nil
}

// bundleDirectoryExists 区分目录不存在和路径类型错误，
// 拒绝把目录链接当作可替换或可清理的分发目录。
func bundleDirectoryExists(name string) (bool, error) {
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode().Type() != os.ModeDir {
		return false, fmt.Errorf("expected an ordinary bundle directory at %s", name)
	}
	return true, nil
}
