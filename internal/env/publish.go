// Package env projects verified cpx build views into C/C++ environments.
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

	"cpx/internal/envshim"
	"cpx/internal/platform"
)

const leaseFile = envshim.LeaseFile

var managed = []string{"generations", "pkgs", "include", "lib", "share", "bin", "activate", "activate.fish", "activate.ps1", "activate.bat"}
var standaloneFiles = []string{"cpx-env.toml", "cpx-env.lock"}

type Transaction struct {
	Root       string
	Close      func() error
	unlockFile func() error
}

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

type swap struct {
	Name      string
	Old, Next bool
}

type journal struct {
	Stage string
	Slots []swap
}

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

func (tx Transaction) Stage() (string, error) {
	return os.MkdirTemp(tx.Root, ".staging-")
}

func transactionDir(name, prefix string) bool {
	id, ok := strings.CutPrefix(name, prefix)
	return ok && id != "" && strings.Trim(id, "0123456789") == ""
}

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
			return // Recovery still needs the staged marker.
		}
	}
	_ = platform.RemoveAll(stage)
}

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
	// Finish all hashing, SDK generation and journal writes before entering
	// the short workspace commit. A failed swap rolls back the lock too.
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

// The journal moves a slot only to an absent destination. Publishing whole
// directories this way also handles transient Windows sharing conflicts.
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
	// The absence of the staged marker records a successful final rename.
	_ = platform.RemoveAll(backup)
	return nil
}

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
			// Without a journal no swap could have started. Its name alone
			// is insufficient to establish ownership of this directory.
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

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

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

func equalFiles(a, b string) (bool, error) {
	first, err := checksum(a)
	if err != nil {
		return false, err
	}
	second, err := checksum(b)
	return first == second, err
}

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
