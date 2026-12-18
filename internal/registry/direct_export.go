package registry

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// ExportOffline 按普通仓库依赖的布局导出原始归档和可选工作区配方。相同摘要只复制一次，
// 复制时再次核实源文件摘要。
func (pkg *DirectPackage) ExportOffline(ctx context.Context, stage string, objects map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if pkg.store == nil || !validDigest(pkg.pin.ArchiveSHA256) {
		return fmt.Errorf("LOCK_INVALID: missing authenticated direct dependency for offline export")
	}
	if pkg.recipe != nil {
		return pkg.store.stageOfflineRecipe(ctx, stage, pkg.recipe, objects)
	}
	name := filepath.Join("archives", pkg.pin.ArchiveSHA256)
	if objects[name] {
		return nil
	}
	destination := filepath.Join(stage, name)
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	if err := copyOfflineSource(ctx, pkg.archive, destination, pkg.pin.ArchiveSHA256, false); err != nil {
		return err
	}
	objects[name] = true
	return nil
}
