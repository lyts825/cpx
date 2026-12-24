package actioncache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"kaede/internal/platform"
)

// GC 按存放时间和引用状态回收动作索引和内容对象。独占缓存锁防止清理正在恢复或发布的文件。
func GC(cacheDir, workspace string, dry bool, maxAge time.Duration) (string, error) {
	return GCContext(context.Background(), cacheDir, workspace, dry, maxAge)
}

// GCContext 允许调用方取消等待，已有可复用的缓存锁时沿用它。
// 没有环境引用快照时保留组件变体。
func GCContext(ctx context.Context, cacheDir, workspace string, dry bool, maxAge time.Duration) (summary string, resultErr error) {
	return GCWithVariants(ctx, cacheDir, workspace, dry, maxAge, nil)
}

// GCWithVariants 先保护环境引用的组件变体，再沿动作映射标记可达对象。
// pinned 为 nil 表示无法确定环境引用，不能据此推断所有变体均无人使用。
func GCWithVariants(ctx context.Context, cacheDir, workspace string, dry bool, maxAge time.Duration, pinned map[string]bool) (summary string, resultErr error) {
	if maxAge < 0 {
		return "", errors.New("action cache GC age cannot be negative")
	}
	cacheDir, err := filepath.Abs(cacheDir)
	if err != nil {
		return "", err
	}
	s := store{cacheDir}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lease, err := s.lease(ctx, platform.ExclusiveLease)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, lease()) }()

	refs, err := s.gcReferences()
	if err != nil {
		return "", err
	}

	before := time.Now().Add(-maxAge)
	objects := make(map[string]bool)
	var variants []string
	err = s.walkVariants(ctx, func(v Variant, fields variantFields, d fs.DirEntry) error {
		info, err := d.Info()
		if err != nil {
			return err
		}
		if pinned != nil && !pinned[v.BuildID] && !refs.unreadable && info.ModTime().Before(before) {
			variants = append(variants, s.variantPath(v.BuildID))
			return nil
		}
		// 保留变体时必须同时保留其成品和对应的动作记录。多个变体可能共用同一个内容对象。
		for _, file := range v.Files {
			objects[digestPrefix+file.SHA256] = true
		}
		for _, action := range fields.Evidence.Actions {
			refs.actions[action.Key] = true
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	var mappingPaths []string
	for _, group := range []struct {
		name string
		keys map[string]bool
	}{
		{name: "actions", keys: refs.actions},
		{name: "discovery", keys: refs.discoveries},
	} {
		if refs.unreadable {
			break
		}
		dir := filepath.Join(cacheDir, group.name, "sha256")
		err := walkFiles(dir, func(path string, entry fs.DirEntry) error {
			if filepath.Dir(path) != dir || !isMappingName(entry.Name()) {
				return nil
			}
			key := digestPrefix + strings.TrimSuffix(entry.Name(), ".json")
			var mapping actionMapping
			if !readJSON(path, &mapping) || mapping.Key != key || !validDigest(mapping.Manifest) {
				return fmt.Errorf("cannot read action cache mapping %s", path)
			}
			fi, err := entry.Info()
			if err != nil {
				return err
			}
			// 只有不受引用保护且已达到回收期限的映射才进入删除集合。
			// 其余映射引用的清单及产物必须保留到下一轮。
			if !group.keys[key] && fi.ModTime().Before(before) {
				mappingPaths = append(mappingPaths, path)
				return nil
			}
			objects[mapping.Manifest] = true
			if group.name == "actions" {
				manifest, ok := s.mapping(key)
				if !ok {
					return fmt.Errorf("cannot read live action cache manifest for %s", key)
				}
				for _, output := range manifest.Outputs {
					objects[output.Digest] = true
				}
			}
			return nil
		})
		if err != nil {
			return "", err
		}
	}

	var objectPaths []string
	var objectBytes int64
	dir := filepath.Join(cacheDir, "action-cas", "sha256")
	err = walkFiles(dir, func(path string, entry fs.DirEntry) error {
		digest := digestPrefix + entry.Name()
		if refs.unreadable || !validDigest(digest) || s.objectPath(digest) != path || objects[digest] {
			return nil
		}
		fi, err := entry.Info()
		if err != nil {
			return err
		}
		if fi.ModTime().Before(before) {
			objectPaths = append(objectPaths, path)
			objectBytes += fi.Size()
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	// 动作必须先持有缓存共享锁才能使用逐键锁。此处持有独占锁，可以安全回收闲置的锁文件。
	lockPaths, err := agedActionLocks(cacheDir, before)
	if err != nil {
		return "", err
	}
	verb := "预计回收"
	quarantined := refs.corrupt
	// 预览和实际回收使用同一份候选列表，只有实际回收才移动损坏记录并删除过期对象。
	if !dry {
		verb = "已回收"
		var warnings []string
		quarantined, warnings = s.quarantineDiagnostics(refs.corrupt)
		refs.warnings = append(refs.warnings, warnings...)
		for _, paths := range [][]string{refs.stale, variants, mappingPaths, objectPaths, lockPaths} {
			for _, path := range paths {
				if err := platform.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return "", fmt.Errorf("collect action cache %s: %w", path, err)
				}
			}
		}
	}
	var report strings.Builder
	if len(variants) > 0 {
		fmt.Fprintf(&report, "%s %d 条无引用的组件变体索引。\n", verb, len(variants))
	}
	fmt.Fprintf(&report, "%s %d 条无引用的动作缓存映射及 %d 个内容对象（%d 字节）。\n", verb, len(mappingPaths), len(objectPaths), objectBytes)
	fmt.Fprintf(&report, "%s %d 条失效工作区诊断记录及 %d 个空闲动作锁。\n", verb, len(refs.stale), len(lockPaths))
	fmt.Fprint(&report, "保留仍存在的工作区引用")
	if workspace != "" && filepath.Clean(workspace) != "." {
		fmt.Fprintf(&report, "，含 %s", workspace)
	}
	fmt.Fprintln(&report, "。")
	for _, warning := range refs.warnings {
		fmt.Fprintln(&report, "警告", warning)
	}
	quarantine := "已隔离"
	if dry {
		quarantine = "预计隔离"
	}
	for _, path := range quarantined {
		fmt.Fprintf(&report, "警告 %s损坏的动作诊断记录 %s\n", quarantine, path)
	}
	return report.String(), nil
}

// cacheReferences 分开保存需保护的动作与扫描记录、已失效的工作区记录和可隔离的损坏记录。
// 无法读取的记录仍可能持有有效引用。
type cacheReferences struct {
	actions, discoveries map[string]bool
	stale, corrupt       []string
	warnings             []string
	unreadable           bool
}

// gcReferences 扫描所有工作区的诊断记录，保留当前和上一次不同输入的引用，
// 同一目录只检查一次。只有确认工作区不再存在时才把对应记录列为过期。
func (s store) gcReferences() (cacheReferences, error) {
	refs := cacheReferences{actions: make(map[string]bool), discoveries: make(map[string]bool)}
	checked := make(map[string]bool)
	err := walkFiles(s.diagnostics(""), func(path string, entry fs.DirEntry) error {
		if !isMappingName(entry.Name()) {
			return nil
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			// 读取失败不能证明记录已损坏，未知引用仍可能保护有效内容，此轮需保守保留。
			refs.unreadable = true
			refs.warnings = append(refs.warnings, fmt.Sprintf("无法读取动作诊断记录 %s（%v）。保留动作缓存映射及内容对象。", path, err))
			return nil
		}
		var record diagnosticRecord
		if json.Unmarshal(data, &record) != nil || !s.validDiagnostic(path, record) {
			refs.corrupt = append(refs.corrupt, path)
			return nil
		}
		id := pathID(record.Workspace)
		missing, ok := checked[id]
		if !ok {
			info, statErr := os.Stat(record.Workspace)
			missing = errors.Is(statErr, os.ErrNotExist) || statErr == nil && !info.IsDir()
			if statErr != nil && !missing {
				refs.warnings = append(refs.warnings, fmt.Sprintf("无法检查工作区 %s（%v）。保留其动作缓存引用。", record.Workspace, statErr))
			}
			checked[id] = missing
		}
		if missing {
			refs.stale = append(refs.stale, path)
			return nil
		}
		for _, action := range []diagnosticAction{record.Current, record.Previous} {
			if action.Key != "" {
				refs.actions[action.Key] = true
			}
			if action.Discovery != "" {
				refs.discoveries[action.Discovery] = true
			}
		}
		return nil
	})
	return refs, err
}

// validDiagnostic 核对记录所在目录、文件名和内部摘要格式，
// 防止其他工作区的文件被误当作本地引用。
func (s store) validDiagnostic(path string, record diagnosticRecord) bool {
	if !filepath.IsAbs(record.Workspace) || pathID(filepath.Dir(path)) != pathID(s.diagnostics(record.Workspace)) {
		return false
	}
	if filepath.Base(path) != digestName(record.identity())+".json" {
		return false
	}
	for _, action := range []diagnosticAction{record.Current, record.Previous} {
		if action.Key != "" && !validDigest(action.Key) || action.Discovery != "" && !validDigest(action.Discovery) {
			return false
		}
	}
	return true
}

// quarantineDiagnostics 将已确认损坏的诊断移入本轮独立的隔离目录。逐项报告移动失败，
// 保留无法处理的原文件。
func (s store) quarantineDiagnostics(paths []string) (moved, warnings []string) {
	if len(paths) == 0 {
		return nil, nil
	}
	root := filepath.Join(s.dir, "diagnostics", "quarantine")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, []string{fmt.Sprintf("无法为 %d 条损坏的动作诊断记录创建隔离目录（%v）", len(paths), err)}
	}
	dir, err := os.MkdirTemp(root, "actions-")
	if err != nil {
		return nil, []string{fmt.Sprintf("无法为 %d 条损坏的动作诊断记录创建隔离目录（%v）", len(paths), err)}
	}
	for _, path := range paths {
		name := filepath.Base(filepath.Dir(path)) + "-" + filepath.Base(path)
		if err := platform.Rename(path, filepath.Join(dir, name)); err != nil {
			warnings = append(warnings, fmt.Sprintf("无法隔离损坏的动作诊断记录 %s（%v）", path, err))
			continue
		}
		moved = append(moved, path)
	}
	if len(moved) == 0 {
		_ = platform.Remove(dir)
	}
	return moved, warnings
}

// agedActionLocks 只在动作锁目录的直接子项中筛选过期且名称符合动作摘要的锁文件。
func agedActionLocks(cacheDir string, before time.Time) ([]string, error) {
	dir := filepath.Join(cacheDir, "leases", "actions")
	var paths []string
	err := walkFiles(dir, func(path string, entry fs.DirEntry) error {
		name, found := strings.CutSuffix(entry.Name(), ".lock")
		if filepath.Dir(path) != dir || !found || !validDigest(digestPrefix+name) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().Before(before) {
			paths = append(paths, path)
		}
		return nil
	})
	return paths, err
}

// isMappingName 要求索引文件名由完整的小写十六进制摘要及 JSON 扩展名组成。
func isMappingName(name string) bool {
	return strings.HasSuffix(name, ".json") && validDigest(digestPrefix+strings.TrimSuffix(name, ".json"))
}

// walkFiles 对尚未创建的缓存子目录按空目录处理。只访问普通文件，其他遍历错误继续向上传递。
func walkFiles(dir string, visit func(string, fs.DirEntry) error) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if path == dir && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			return visit(path, entry)
		}
		return nil
	})
}
