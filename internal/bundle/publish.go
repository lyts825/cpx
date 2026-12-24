package bundle

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	platformfs "kaede/internal/platform"
)

// publish 按应用名取得独占锁，恢复可能中断的发布，写好完整暂存目录后再替换目标。
// 成功时把锁的释放权交给使用方，失败时由当前调用负责解锁。
func publish(ctx context.Context, base, name string, write func(string) error) (release func() error, resultErr error) {
	dest := filepath.Join(base, name)
	id := sha256.Sum256([]byte(strings.ToLower(name)))
	work := filepath.Join(base, fmt.Sprintf(".cpx-publish-%x", id[:8]))
	if err := makeBundleDirectory(work); err != nil {
		return nil, err
	}
	unlock, err := platformfs.LeaseFile(ctx, filepath.Join(work, "lock"), platformfs.ExclusiveLease)
	if err != nil {
		return nil, fmt.Errorf("lock distribution %s: %w", dest, err)
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, unlock())
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	backup := filepath.Join(work, "previous")
	for _, dir := range []string{dest, backup} {
		if _, err := bundleDirectoryExists(dir); err != nil {
			return nil, err
		}
	}
	// 先恢复旧版本再清理上次遗留的暂存目录，避免在新版本写入失败时丢失可用版本。
	hasDest, err := platformfs.RecoverDirectory(dest, backup)
	if err != nil {
		return nil, err
	}
	stage := filepath.Join(work, "stage")
	if _, err := bundleDirectoryExists(stage); err != nil {
		return nil, err
	}
	if err := platformfs.RemoveAll(stage); err != nil {
		return nil, err
	}
	if err := os.Mkdir(stage, 0o755); err != nil {
		return nil, err
	}
	defer platformfs.RemoveAll(stage)
	if err := write(stage); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := platformfs.PublishDirectory(stage, dest, backup, hasDest); err != nil {
		return nil, err
	}
	return unlock, nil
}
