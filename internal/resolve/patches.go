package resolve

import (
	"errors"
	"fmt"
	"os"

	"kaede/internal/model"
)

// appliedPatch 保存补丁后的实际目录和可写入依赖图的摘要信息。
type appliedPatch struct {
	dir  string
	info *model.SourcePatches
}

// patchPackage 用注册表名和包名定位工作区补丁组，应用结果则按精确包标识区分。
func patchPackage(c *choice) string {
	return c.snapshot.Name + "/" + c.manifest.Port.Name
}

// materializeResolvedPatches 对需要补丁或覆盖文件的注册表包逐个还原并校验。
// 同一包跨任务只处理一次，
// 直连包由其来源逻辑自行还原。成功后把最终树摘要补入锁记录。
func materializeResolvedPatches(w *workspace, results []resolved, lock *lockFile, holdSource func(func() error)) (map[string]appliedPatch, error) {
	var pending map[string]*packageLock
	for i := range lock.Packages {
		p := &lock.Packages[i]
		if p.Kind == directKind || len(p.PatchSHA256) == 0 && p.OverlaySHA256 == "" {
			continue
		}
		if pending == nil {
			pending = make(map[string]*packageLock)
		}
		pending[p.ID] = p
	}
	if len(pending) == 0 {
		return nil, nil
	}
	applied := make(map[string]appliedPatch, len(pending))
	var releases []func() error
	var hold func(func() error)
	if holdSource != nil {
		hold = func(release func() error) { releases = append(releases, release) }
	}
	for _, result := range results {
		for _, key := range orderedPackages(result.nodes) {
			c := result.nodes[key]
			p := pending[c.id]
			if p == nil {
				continue
			}
			// 重放时把锁中的结果摘要交给注册表核验，首次求解时使用实际计算出的结果。
			dir, effective, err := c.snapshot.MaterializePatched(c.recipe, w.root, w.manifest.Patches[patchPackage(c)], p.EffectiveSourceTreeSHA256, hold)
			if err != nil {
				for _, release := range releases {
					_ = release()
				}
				j := result.job
				return nil, fmt.Errorf("%s (host=%s target=%s): %s: %w", j.domain, j.row.Host, j.row.Target, result.state.paths[key], err)
			}
			p.EffectiveSourceTreeSHA256 = effective
			applied[p.ID] = appliedPatch{dir: dir, info: &model.SourcePatches{
				SHA256: p.PatchSHA256, OverlaySHA256: p.OverlaySHA256,
				OriginalTreeSHA256: p.SourceTreeSHA256, EffectiveTreeSHA256: effective,
			}}
			delete(pending, p.ID)
		}
	}
	for _, release := range releases {
		holdSource(release)
	}
	return applied, nil
}

// confirmWorkspacePatchFiles 提交或重放结束前重新读取声明的补丁，
// 区分文件缺失与内容不可信，
// 避免把求解过程中发生的本地修改静默带入结果。
func confirmWorkspacePatchFiles(w *workspace) error {
	for _, name := range sortedKeys(w.manifest.Patches) {
		for _, patch := range w.manifest.Patches[name] {
			if _, err := model.ReadWorkspacePatch(w.root, patch); err != nil {
				code := "ARTIFACT_UNTRUSTED"
				if errors.Is(err, os.ErrNotExist) {
					code = "OFFLINE_OBJECT_MISSING"
				}
				return fmt.Errorf("%s: %s patch %q: %w", code, name, patch.Path, err)
			}
		}
	}
	return nil
}
