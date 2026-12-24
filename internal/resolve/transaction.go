package resolve

import (
	"bytes"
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

// journalName 位于工作区的 .cpx 目录，记录清单与锁文件联合更新的恢复信息。
const journalName = "resolve-transaction.json"

// errWorkspaceChanged 是上层重试的依据，专指求解后读到的工作区输入或锁内容发生变化。
var errWorkspaceChanged = errors.New("WORKSPACE_CHANGED: resolution inputs or kaede.lock changed during resolution")

// lockWorkspace 为修改操作申请独占锁，读取操作只共享已有锁。
// 工作区尚无锁文件时，只读命令不创建目录或文件，调用方仍可统一释放。
func lockWorkspace(root string, readOnly bool) (func(), error) {
	dir := filepath.Join(root, ".kaede")
	if !readOnly {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	path := filepath.Join(dir, "resolve.lock")
	flags := os.O_CREATE | os.O_RDWR
	mode := platform.ExclusiveLease
	if readOnly {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return func() {}, nil
		} else if err != nil {
			return nil, err
		}
		flags = os.O_RDONLY
		mode = platform.SharedLease
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	release, err := platform.LeaseFileWithFlags(ctx, path, mode, flags)
	if err != nil {
		return nil, fmt.Errorf("WORKSPACE_BUSY: %s: %w", path, err)
	}
	return func() { _ = release() }, nil
}

// manifestChange 保存单份清单在事务前后的完整字节，恢复时可据此识别外部修改。
type manifestChange struct {
	Path          string
	Before, After []byte
}

// journal 记录一组清单与同一份锁文件的前后状态，用于进程中断后判断更新是否已经完整落盘。
type journal struct {
	// 单清单保留旧字段。多清单只使用 Manifests，避免旧客户端误恢复其中一部分。
	Manifests      []manifestChange `json:",omitempty"`
	BeforeManifest []byte
	BeforeLock     []byte
	AfterManifest  []byte
	AfterLock      []byte
	ManifestPath   string `json:",omitempty"`
}

// checkTransaction 打开工作区时检查上一次更新是否中断，
// 只读操作发现未完成的事务时只报告错误。
func checkTransaction(root string, readOnly bool) error {
	return recoverTransaction(root, readOnly, false)
}

// recoverTransaction 比对日志中的前后快照。完整提交只需清除日志，部分提交应恢复到原状态。
// 显式回滚用于写入流程已发现失败的情况，即使所有文件都已替换也要尝试恢复。
func recoverTransaction(root string, readOnly, rollback bool) error {
	path := filepath.Join(root, ".kaede", journalName)
	data, err := readOptional(path)
	if err != nil || data == nil {
		return err
	}
	if readOnly {
		return fmt.Errorf("WORKSPACE_TRANSACTION_PENDING: run kaede lock to recover the interrupted dependency update")
	}
	var record journal
	if err := json.Unmarshal(data, &record); err != nil {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s: %w", path, err)
	}
	if len(record.AfterLock) == 0 {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s lacks the expected lock bytes", path)
	}
	// 先把旧版的单清单记录转换成列表。两种记录同时出现时无法判断恢复范围，必须拒绝。
	if len(record.Manifests) == 0 {
		if record.ManifestPath == "" {
			record.ManifestPath = "kaede.toml"
		}
		record.Manifests = []manifestChange{{record.ManifestPath, record.BeforeManifest, record.AfterManifest}}
	} else if record.BeforeManifest != nil || record.AfterManifest != nil || record.ManifestPath != "" {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: ambiguous manifest records in %s", path)
	}
	// 回滚前检查整组路径与内容。任何文件既不匹配旧值也不匹配新值时，都要保留现场，
	// 防止先恢复部分成员后才发现另一份清单被手工修改。
	seen := map[string]bool{}
	files := make([]manifestChange, 0, len(record.Manifests)+1)
	for _, change := range record.Manifests {
		key := strings.ToLower(change.Path)
		if seen[key] || len(change.Before) == 0 || len(change.After) == 0 {
			return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: invalid or duplicate manifest %q", change.Path)
		}
		seen[key] = true
		name, err := checkedEditPath(root, change.Path)
		if err != nil {
			return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: %s: %w", path, err)
		}
		change.Path = name
		files = append(files, change)
	}
	files = append(files, manifestChange{filepath.Join(root, "kaede.lock"), record.BeforeLock, record.AfterLock})
	complete := true
	var restore []manifestChange
	for _, change := range files {
		actual, err := readOptional(change.Path)
		if err != nil {
			return err
		}
		before, after := equalContent(actual, change.Before), equalContent(actual, change.After)
		if !before && !after {
			return fmt.Errorf("WORKSPACE_TRANSACTION_CONFLICT: %s changed after the interrupted update; preserve %s and review the current files", change.Path, path)
		}
		if !after {
			complete = false
		}
		if !before {
			restore = append(restore, change)
		}
	}
	if rollback || !complete {
		for _, change := range restore {
			conflict := fmt.Errorf("WORKSPACE_TRANSACTION_CONFLICT: %s changed during recovery; preserve %s", change.Path, path)
			if err := restorePublishedFile(change.Path, change.After, change.Before, conflict); err != nil {
				return err
			}
		}
	}
	return platform.Remove(path)
}

// commitBoth 先写恢复日志，再逐份替换清单，最后发布锁文件。单文件替换各自原子完成，
// 跨文件一致性由日志、内容复核和失败恢复共同保证。
func commitBoth(root string, edit *manifestEdit, beforeLock, afterLock []byte) error {
	edits := edit.all()
	if len(edits) == 0 {
		return fmt.Errorf("WORKSPACE_TRANSACTION_INVALID: missing manifest edits")
	}
	record := journal{BeforeLock: beforeLock, AfterLock: afterLock}
	seen := map[string]bool{}
	for _, m := range edits {
		if _, err := checkedEditPath(root, m.path); err != nil {
			return err
		}
		key := strings.ToLower(m.path)
		if seen[key] {
			return fmt.Errorf("MANIFEST_INVALID: ambiguous member path %q", m.path)
		}
		seen[key] = true
		if len(edits) == 1 {
			record.ManifestPath, record.BeforeManifest, record.AfterManifest = m.path, m.before, m.after
		} else {
			record.Manifests = append(record.Manifests, manifestChange{m.path, m.before, m.after})
		}
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := filepath.Join(root, ".kaede", journalName)
	if err := atomicWrite(path, data); err != nil {
		return err
	}
	lockPath := filepath.Join(root, "kaede.lock")
	if err := requireContent(lockPath, beforeLock); err != nil {
		return errors.Join(err, platform.Remove(path))
	}
	if err := edit.checkUnchanged(root); err != nil {
		return errors.Join(err, platform.Remove(path))
	}
	// 尚未修改清单时只需撤掉日志。替换开始后的失败必须走恢复路径，并同时报告恢复错误。
	abort := func(err error) error { return errors.Join(err, recoverTransaction(root, false, true)) }
	for i, m := range edits {
		file, err := checkedEditPath(root, m.path)
		if err == nil {
			err = requireContent(file, m.before)
		}
		if err != nil {
			if i == 0 {
				return errors.Join(err, platform.Remove(path))
			}
			return abort(err)
		}
		if err := atomicWrite(file, m.after); err != nil {
			return abort(err)
		}
	}
	// 发布锁之前再次核对所有清单，防止外部编辑器在两次文件替换之间改动已写入的成员。
	for _, m := range edits {
		file, err := checkedEditPath(root, m.path)
		if err != nil {
			return abort(err)
		}
		if err := requireContent(file, m.after); err != nil {
			return abort(err)
		}
	}
	if err := requireContent(lockPath, beforeLock); err != nil {
		return abort(err)
	}
	if err := atomicWrite(lockPath, afterLock); err != nil {
		return abort(err)
	}
	return platform.Remove(path)
}

// checkedEditPath 限制编辑对象为根或成员下的 kaede.toml。
// 已有目录解析链接后仍须对应原相对位置，
// 已有清单本身也必须是普通文件。
func checkedEditPath(root, name string) (string, error) {
	local := filepath.FromSlash(name)
	if !fs.ValidPath(name) || !filepath.IsLocal(local) || filepath.Base(local) != "kaede.toml" || strings.ContainsAny(name, "\\:") {
		return "", fmt.Errorf("MANIFEST_INVALID: editable member manifest must be inside the workspace: %q", name)
	}
	destination := filepath.Join(root, local)
	dir, err := filepath.EvalSymlinks(filepath.Dir(destination))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return destination, nil
		}
		return "", err
	}
	actualRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	relativeDir, err := filepath.Rel(actualRoot, dir)
	if err != nil || relativeDir != filepath.Dir(local) {
		return "", fmt.Errorf("MANIFEST_INVALID: member manifest directory changed: %q", name)
	}
	info, err := os.Lstat(destination)
	if errors.Is(err, os.ErrNotExist) {
		return destination, nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("MANIFEST_INVALID: editable member manifest is not a regular file: %q", name)
	}
	return destination, nil
}

// unchanged 重读根清单与锁文件，确认它们仍对应开始求解时的快照。
func unchanged(root string, beforeManifest, beforeLock []byte) error {
	return unchangedFiles(filepath.Join(root, "kaede.toml"), filepath.Join(root, "kaede.lock"), beforeManifest, beforeLock)
}

// unchangedFiles 逐一比较指定清单和锁文件的原始内容，任一变化都使本次结果失效。
func unchangedFiles(manifestPath, lockPath string, beforeManifest, beforeLock []byte) error {
	if err := requireContent(manifestPath, beforeManifest); err != nil {
		return err
	}
	return requireContent(lockPath, beforeLock)
}

// requireContent 用完整内容检查并发修改，避免仅凭文件时间或长度判断是否可以安全提交。
func requireContent(path string, expected []byte) error {
	data, err := readOptional(path)
	if err != nil {
		return err
	}
	if !equalContent(data, expected) {
		return errWorkspaceChanged
	}
	return nil
}

// deferredBuildLock 返回构建完成后调用的提交函数。
// 重新加锁时允许另一构建先写出完全相同的锁，
// 若清单已变或出现第三种锁内容，则保留现状并拒绝过期结果。
func deferredBuildLock(w *workspace, manifest, before, after []byte, register func() error) BuildCommit {
	return func(activate func() error) error {
		release, err := lockWorkspace(w.root, false)
		if err != nil {
			return err
		}
		defer release()
		if err := checkTransaction(w.root, true); err != nil {
			return err
		}
		path := filepath.Join(w.root, "kaede.lock")
		current, err := readOptional(path)
		if err != nil {
			return err
		}
		if !equalContent(current, before) && !equalContent(current, after) {
			return errWorkspaceChanged
		}
		if err := register(); err != nil {
			return err
		}
		if err := unchanged(w.root, manifest, current); err != nil {
			return err
		}
		if err := confirmWorkspaceInputs(w, manifest, nil); err != nil {
			return err
		}
		write := !equalContent(current, after)
		if write {
			if err := atomicWrite(path, after); err != nil {
				return err
			}
		}
		if activate == nil {
			return nil
		}
		// 激活失败时只撤销本次实际写入的锁。其他构建已发布的同内容锁仍由原发布者持有。
		if err := activate(); err != nil {
			if !write {
				return err
			}
			return errors.Join(err, restorePublishedFile(path, after, current, errWorkspaceChanged))
		}
		return nil
	}
}

// restorePublishedFile 回滚前再次核对当前文件仍是本次发布的版本。原文件缺失时删除新文件，
// 否则恢复原字节，遇到外部修改则保留它并报告冲突。
func restorePublishedFile(path string, published, previous []byte, conflict error) error {
	actual, err := readOptional(path)
	if err != nil {
		return err
	}
	if !equalContent(actual, published) {
		return conflict
	}
	if previous == nil {
		return platform.Remove(path)
	}
	return atomicWrite(path, previous)
}

// equalContent 区分不存在的文件和已存在的零字节文件。
// 单独使用 bytes.Equal 会把二者视为相同。
func equalContent(a, b []byte) bool {
	return (a == nil) == (b == nil) && bytes.Equal(a, b)
}

// readOptional 用 nil 表示文件不存在，权限错误等其他读取失败必须继续上报。
func readOptional(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// atomicWrite 原子替换工作区文件。事务日志含清单和锁的完整内容，仅允许所有者读写，
// 普通文件沿用已有权限，新建时采用默认权限。
func atomicWrite(path string, data []byte) error {
	if filepath.Base(path) == journalName {
		return platform.WriteFile(path, data, 0o600)
	}
	mode := os.FileMode(0o644)
	if old, err := os.Stat(path); err == nil {
		mode = old.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return platform.WriteFile(path, data, mode)
}
