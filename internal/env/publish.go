// Package env 从已验证的构建视图生成 C/C++ 开发环境，
// 负责组件布局、环境激活、归属校验和中断恢复。
package env

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"kaede/internal/envshim"
	"kaede/internal/platform"
)

// leaseFile 与独立工具入口共用同一个文件锁，使环境更新不会替换当前命令正在读取的内容。
const leaseFile = envshim.LeaseFile

// managed 列出发布事务管理的顶层文件和目录，遍历、归属检查和恢复都以此为边界。
var managed = []string{"generations", "pkgs", "include", "lib", "share", "bin", "activate", "activate.fish", "activate.ps1", "activate.bat"}

// standaloneFiles 是独立环境里可由用户编辑的清单和锁文件，仅在有新状态时参与发布。
var standaloneFiles = []string{"cpx-env.toml", "cpx-env.lock"}

// Transaction 在修改环境期间同时持有目录和文件租约。删除环境前可单独解除文件锁，
// 目录锁保留至 Close。
type Transaction struct {
	Root       string
	Close      func() error
	unlockFile func() error
}

// Begin 创建或打开环境根目录，依次尝试取得目录与文件独占权，
// 先恢复中断的事务再允许新的修改。
func Begin(root string) (Transaction, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return Transaction{}, err
	}
	if _, err := platform.DirectoryExists(root); err != nil {
		return Transaction{}, err
	}
	dirRelease, ok, err := platform.TryDirectoryLease(root)
	if err != nil || !ok {
		return Transaction{}, fmt.Errorf("ENV_BUSY: 无法取得目录租约 %s: %v", root, err)
	}
	release, ok, err := platform.TryLeaseFile(filepath.Join(root, leaseFile), platform.ExclusiveLease)
	if err != nil {
		return Transaction{}, errors.Join(err, dirRelease())
	}
	if !ok {
		_ = dirRelease()
		return Transaction{}, fmt.Errorf("ENV_BUSY: %s", root)
	}
	tx := Transaction{Root: root, unlockFile: release, Close: func() error { return errors.Join(release(), dirRelease()) }}
	if err := tx.recover(); err != nil {
		return Transaction{}, errors.Join(err, tx.Close())
	}
	return tx, nil
}

// swap 记录某个顶层路径在切换前后是否应存在，恢复时据此区分新增、替换和移除。
type swap struct {
	Name      string
	Old, Next bool
}

// journal 在首次移动前持久化暂存目录名和全部切换项，恢复时结合磁盘上的实际位置判断进度。
type journal struct {
	Stage string
	Slots []swap
}

// Check 核对已有环境的种类、目标、配置和成员绑定。首次初始化时禁止接管同名的未登记内容。
func (tx Transaction) Check(m envshim.Metadata, clear bool) error {
	old, err := envshim.LoadMetadata(tx.Root)
	if err == nil {
		if old.Kind != m.Kind || old.Target != m.Target || old.Profile != m.Profile || old.Member != m.Member {
			if !clear {
				return fmt.Errorf("ENV_MISMATCH: 已绑定 %s / %s / %s", old.Target, old.Profile, old.Member)
			}
		}
		return nil
	}
	if !strings.HasPrefix(err.Error(), "ENV_NOT_FOUND:") {
		return err
	}
	for _, name := range slices.Concat(managed, standaloneFiles) {
		if _, err := os.Lstat(filepath.Join(tx.Root, name)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("ENV_MISMATCH: 目录含未登记的环境文件 %q", name)
		}
	}
	return nil
}

// Stage 在环境根目录中创建独立暂存区，确保后续切换发生在同一文件系统上。
func (tx Transaction) Stage() (string, error) {
	return os.MkdirTemp(tx.Root, ".staging-")
}

// transactionDir 仅识别具有指定前缀和非空十进制后缀的事务目录，
// 实际清理前还要检查归属标记。
func transactionDir(name, prefix string) bool {
	id, ok := strings.CutPrefix(name, prefix)
	return ok && id != "" && strings.Trim(id, "0123456789") == ""
}

// DiscardStage 仅在没有待恢复事务时删除暂存区，避免丢失判断切换是否完成所需的元数据文件。
func (tx Transaction) DiscardStage(stage string) {
	entries, err := os.ReadDir(tx.Root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && transactionDir(e.Name(), ".backup-") {
			if _, err := os.Lstat(filepath.Join(tx.Root, e.Name(), "journal.json")); errors.Is(err, os.ErrNotExist) {
				continue
			}
			return // 恢复过程还要检查暂存区的提交标记。
		}
	}
	_ = platform.RemoveAll(stage)
}

// publish 准备新一代的状态文件、时间戳与恢复日志，再通过可选的工作区保护回调完成目录切换。
func (tx Transaction) publish(ctx context.Context, stage string, m envshim.Metadata, state map[string][]byte, guard func(func() error) error) error {
	if old, err := envshim.LoadMetadata(tx.Root); err == nil {
		if err := checkOwnership(ctx, tx.Root, stage, old, m); err != nil {
			return err
		}
	} else if !strings.HasPrefix(err.Error(), "ENV_NOT_FOUND:") {
		return err
	}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	marker := filepath.Join(stage, envshim.MetadataFile)
	if err := platform.WriteFile(marker, append(body, '\n'), 0o644); err != nil {
		return err
	}
	record := journal{Stage: filepath.Base(stage)}
	names := slices.Clone(managed)
	for _, name := range standaloneFiles {
		if data, ok := state[name]; ok {
			if err := platform.WriteFile(filepath.Join(stage, name), data, 0o644); err != nil {
				return err
			}
			names = append(names, name)
		}
	}
	if err := alignTimestamps(ctx, tx.Root, stage); err != nil {
		return err
	}
	for _, name := range names {
		old, err := exists(filepath.Join(tx.Root, name))
		if err != nil {
			return err
		}
		next, err := exists(filepath.Join(stage, name))
		if err != nil {
			return err
		}
		record.Slots = append(record.Slots, swap{name, old, next})
	}
	backup, err := os.MkdirTemp(tx.Root, ".backup-")
	if err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err == nil {
		err = platform.WriteFile(filepath.Join(backup, "journal.json"), data, 0o600)
	}
	if err != nil {
		return errors.Join(err, platform.RemoveAll(backup))
	}
	// 摘要、SDK 和日志都在进入工作区提交阶段前准备好，缩短持锁时间。
	// 切换失败时，工作区锁文件的更新也能随之回滚。
	started := false
	swap := func() error {
		started = true
		return tx.activate(ctx, stage, backup, marker, record)
	}
	if guard == nil {
		return swap()
	}
	err = guard(swap)
	if !started {
		if err == nil {
			err = fmt.Errorf("WORKSPACE_CHANGED: activation skipped")
		}
		return errors.Join(err, platform.RemoveAll(backup))
	}
	return err
}

// moveSlot 仅向不存在的目的路径移动文件或整个目录，目录发布还会处理 Windows 临时共享冲突。
func moveSlot(from, to string) error {
	if _, err := os.Lstat(to); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return fmt.Errorf("ENV_UNOWNED: 目标路径已存在 %s", to)
	}
	st, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return platform.PublishNewDirectory(from, to)
	}
	return platform.Rename(from, to)
}

// activate 逐项备份旧内容并移入新内容，最后改名元数据文件作为提交点。
// 任一步失败都尝试按日志恢复。
func (tx Transaction) activate(ctx context.Context, stage, backup, marker string, record journal) error {
	fail := func(err error) error {
		return fmt.Errorf("ENV_BUSY: 切换环境失败: %w", errors.Join(err, tx.restore(backup, record)))
	}
	for _, slot := range record.Slots {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		dest := filepath.Join(tx.Root, slot.Name)
		if slot.Old {
			if err := moveSlot(dest, filepath.Join(backup, slot.Name)); err != nil {
				return fail(err)
			}
		}
		if slot.Next {
			if err := moveSlot(filepath.Join(stage, slot.Name), dest); err != nil {
				return fail(err)
			}
		}
	}
	if err := platform.Rename(marker, filepath.Join(tx.Root, envshim.MetadataFile)); err != nil {
		return fail(err)
	}
	// 暂存区中不再有元数据文件，恢复流程据此认定最后一次改名已成功。
	_ = platform.RemoveAll(backup)
	return nil
}

// restore 根据暂存标记决定回滚还是仅清理。尚未提交时逆序撤回已移入的新项，然后恢复旧内容。
func (tx Transaction) restore(backup string, record journal) error {
	stage := filepath.Join(tx.Root, record.Stage)
	pending, err := exists(filepath.Join(stage, envshim.MetadataFile))
	if err != nil {
		return err
	}
	if pending {
		for i := len(record.Slots) - 1; i >= 0; i-- {
			slot := record.Slots[i]
			source, dest := filepath.Join(stage, slot.Name), filepath.Join(tx.Root, slot.Name)
			prev := filepath.Join(backup, slot.Name)
			saved, err := exists(prev)
			if err != nil {
				return err
			}
			unmoved, err := exists(source)
			if err != nil {
				return err
			}
			// 新项已离开暂存区，且旧项已备份或原本不存在，才能认定目标位置是本次移入的新项。
			if slot.Next && !unmoved && (saved || !slot.Old) {
				if err := moveSlot(dest, source); err != nil {
					return err
				}
			}
			if saved {
				if err := moveSlot(prev, dest); err != nil {
					return err
				}
			}
		}
	}
	if err := platform.RemoveAll(backup); err != nil {
		return err
	}
	return platform.RemoveAll(stage)
}

// recover 检查备份日志、允许的路径集合及暂存标记，逐项恢复中断事务，
// 再清理有明确归属的遗留暂存区。
func (tx Transaction) recover() error {
	entries, err := os.ReadDir(tx.Root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !transactionDir(entry.Name(), ".backup-") {
			continue
		}
		dir := filepath.Join(tx.Root, entry.Name())
		data, err := os.ReadFile(filepath.Join(dir, "journal.json"))
		if errors.Is(err, os.ErrNotExist) {
			// 未写出日志就不可能开始切换。仅凭目录名不能确认归属，因此保留该目录。
			continue
		}
		var record journal
		if err != nil || json.Unmarshal(data, &record) != nil ||
			!transactionDir(record.Stage, ".staging-") || len(record.Slots) == 0 {
			return fmt.Errorf("ENV_CORRUPT: 无法恢复环境事务 %s", dir)
		}
		known := map[string]bool{"journal.json": true}
		for _, slot := range record.Slots {
			if known[slot.Name] || !slices.Contains(managed, slot.Name) && !slices.Contains(standaloneFiles, slot.Name) {
				return fmt.Errorf("ENV_CORRUPT: 环境事务含未知路径 %q", slot.Name)
			}
			known[slot.Name] = true
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, file := range files {
			if !known[file.Name()] {
				return unowned(dir, file.Name())
			}
		}
		stage := filepath.Join(tx.Root, record.Stage)
		if fi, err := os.Lstat(stage); err == nil {
			if !fi.IsDir() {
				return unowned(tx.Root, record.Stage)
			}
			marker, readErr := os.ReadFile(filepath.Join(stage, ".cpx-stage"))
			if readErr != nil || string(marker) != record.Stage {
				if _, err := os.Lstat(filepath.Join(stage, envshim.MetadataFile)); err != nil {
					return unowned(tx.Root, record.Stage)
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := tx.restore(dir, record); err != nil {
			return fmt.Errorf("ENV_BUSY: 无法恢复环境事务: %w", err)
		}
	}
	for _, entry := range entries {
		if entry.IsDir() && transactionDir(entry.Name(), ".staging-") {
			id, err := os.ReadFile(filepath.Join(tx.Root, entry.Name(), ".cpx-stage"))
			if err != nil || string(id) != entry.Name() {
				continue
			}
			if err := platform.RemoveAll(filepath.Join(tx.Root, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// exists 不跟随符号链接判断路径是否存在，只有明确的不存在错误才算缺失。
func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// alignTimestamps 为字节未变的文件沿用原修改时间。变化文件至少比旧时间晚一秒，
// 便于增量构建工具识别更新。
func alignTimestamps(ctx context.Context, root, stage string) error {
	now := time.Now()
	return filepath.WalkDir(stage, func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(stage, file)
		if err != nil {
			return err
		}
		old := filepath.Join(root, rel)
		info, err := os.Lstat(old)
		mtime := now
		if err == nil && info.Mode().IsRegular() {
			same, err := equalFiles(old, file)
			if err != nil {
				return err
			}
			if same {
				mtime = info.ModTime()
			} else if next := info.ModTime().Add(time.Second); next.After(mtime) {
				mtime = next
			}
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return os.Chtimes(file, mtime, mtime)
	})
}

// equalFiles 按内容摘要比较两份文件，任一侧读取失败都会阻止时间戳复用。
func equalFiles(a, b string) (bool, error) {
	first, err := checksum(a)
	if err != nil {
		return false, err
	}
	second, err := checksum(b)
	return first == second, err
}

// copyFile 使用指定权限原子写出副本，同时保留读取和关闭源文件时的错误。
func copyFile(source, dest string, mode fs.FileMode) error {
	return platform.AtomicWrite(dest, mode, func(out io.Writer) error {
		in, err := os.Open(source)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		return errors.Join(err, in.Close())
	})
}
