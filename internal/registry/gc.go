package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"cpx/internal/platform"
)

const (
	legacyInventory = "legacy-objects.json"
	collectedPrefix = ".cpx-collected-"
)

type cachedObject struct {
	key, path string
	age       time.Time
	detached  bool
}

// Prune collects aged registry objects while the caller holds the exclusive
// platform cache lease. Readers must retain their shared lease as long as any
// returned source directory is in use.
func Prune(cacheDir string, cutoff time.Time, dryRun bool) (string, error) {
	if cacheDir == "" {
		return "", fmt.Errorf("registry cache directory is required")
	}
	abs, err := filepath.Abs(cacheDir)
	if err != nil {
		return "", err
	}
	s := &Store{cache: filepath.Join(abs, "registry")}
	info, err := os.Lstat(s.cache)
	if errors.Is(err, fs.ErrNotExist) {
		return registryPruneSummary(dryRun, nil, 0, nil), nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("invalid registry cache directory %s", s.cache)
	}
	objects, err := s.cachedObjects()
	if err != nil {
		return "", err
	}
	legacy, err := readLegacyInventory(s.cache)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		legacy = inventory(objects)
	case err != nil:
		return fmt.Sprintf("警告 注册表缓存回收已暂缓，无法读取旧对象清单（%v）。\n", err), nil
	}
	live, err := s.currentReferences()
	if err != nil {
		return fmt.Sprintf("警告 注册表缓存回收已暂缓（%v）。\n", err), nil
	}
	records, err := registryDirEntries(filepath.Join(s.cache, workspaceRecords))
	if err != nil {
		return "", err
	}
	type referenceUpdate struct {
		name   string
		record workspaceRecord
	}
	refDir := filepath.Join(s.cache, workspaceRecords)
	var warnings, retired []string
	var updates []referenceUpdate
	known := make(map[string]bool)
	for _, entry := range records {
		base, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validDigest(base) {
			continue
		}
		name := entry.Name()
		record, err := readWorkspaceRecord(refDir, name)
		if err != nil {
			return fmt.Sprintf("警告 注册表缓存回收已暂缓，无法读取工作区引用 %s（%v）。\n", name, err), nil
		}
		for _, key := range record.Lock {
			known[key] = true
		}
		for _, key := range mirrorsFor(record, record.Lock) {
			known[key] = true
		}
		lock, pending, err := workspaceLock(record.Workspace)
		if errors.Is(err, fs.ErrNotExist) {
			retired = append(retired, name)
			continue
		}
		if err != nil || pending {
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("保留工作区 %s 已知的注册表对象（%v）", record.Workspace, err))
			}
			lock = append(slices.Clone(record.Lock), record.Pending...)
		} else {
			if !slices.Equal(record.Lock, lock) || len(record.Pending) > 0 {
				record.Lock, record.Pending = lock, nil
				updates = append(updates, referenceUpdate{name, record})
			}
			for _, key := range lock {
				known[key] = true
			}
			for _, key := range mirrorsFor(record, lock) {
				known[key] = true
			}
		}
		for _, key := range lock {
			live[key] = true
		}
		for _, key := range mirrorsFor(record, lock) {
			live[key] = true
		}
	}
	// Previously unidentified objects become eligible once a validated
	// workspace lock claims them. Never infer liveness from a proposed lock.
	legacy = slices.DeleteFunc(legacy, func(key string) bool { return known[key] })
	legacySet := make(map[string]bool, len(legacy))
	for _, key := range legacy {
		legacySet[key] = true
	}
	var expired, detached []cachedObject
	for _, obj := range objects {
		if obj.detached {
			detached = append(detached, obj)
		} else if !live[obj.key] && !legacySet[obj.key] && obj.age.Before(cutoff) {
			expired = append(expired, obj)
		}
	}
	if !dryRun {
		for _, update := range updates {
			if err := writeJSONRecord(refDir, update.name, update.record); err != nil {
				return "", fmt.Errorf("update registry reference %s: %w", update.name, err)
			}
		}
		if err := writeJSONRecord(s.cache, legacyInventory, legacy); err != nil {
			return "", fmt.Errorf("write legacy registry inventory: %w", err)
		}
		for _, obj := range detached {
			if err := removeCollectedObject(obj.key, obj.path); err != nil {
				return "", fmt.Errorf("finish collecting registry object %s: %w", obj.key, err)
			}
		}
		for _, obj := range expired {
			path := filepath.Join(filepath.Dir(obj.path), collectedPrefix+filepath.Base(obj.path))
			// Detach the addressable object before deleting its files. Another
			// run can finish a partial removal without blocking re-import.
			if err := platform.Rename(obj.path, path); err != nil {
				return "", fmt.Errorf("detach registry object %s: %w", obj.key, err)
			}
			if err := removeCollectedObject(obj.key, path); err != nil {
				return "", fmt.Errorf("collect registry object %s: %w", obj.key, err)
			}
			if err := removeRegistryRecord(obj.path + ".lock"); err != nil {
				return "", err
			}
		}
		for _, name := range retired {
			path := filepath.Join(refDir, name)
			if err := removeRegistryRecord(path); err != nil {
				return "", err
			}
			if err := removeRegistryRecord(path + ".lock"); err != nil {
				return "", err
			}
		}
	}
	return registryPruneSummary(dryRun, expired, len(legacy), warnings), nil
}

func registryPruneSummary(dryRun bool, expired []cachedObject, legacy int, warnings []string) string {
	verb := "已回收"
	if dryRun {
		verb = "预计回收"
	}
	var report strings.Builder
	for _, warning := range warnings {
		fmt.Fprintf(&report, "警告 %s。\n", warning)
	}
	fmt.Fprintf(&report, "%s %d 个无引用的注册表对象。保留 %d 个未登记归属的旧对象。\n", verb, len(expired), legacy)
	return report.String()
}

func (s *Store) initializeLegacy() error {
	if err := ensureRegistryDirectory(s.cache); err != nil {
		return err
	}
	info, err := os.Lstat(filepath.Join(s.cache, legacyInventory))
	if err == nil {
		if info.Mode().IsRegular() {
			return nil
		}
		return fmt.Errorf("invalid legacy registry inventory")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	release, err := platform.LeaseFile(context.Background(), filepath.Join(s.cache, "legacy-inventory.lock"), platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
	if _, err := readLegacyInventory(s.cache); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	objects, err := s.cachedObjects()
	if err != nil {
		return err
	}
	return writeJSONRecord(s.cache, legacyInventory, inventory(objects))
}

func inventory(objects []cachedObject) []string {
	keys := make([]string, 0, len(objects))
	for _, obj := range objects {
		if !obj.detached && legacyRegistryObject(obj.key) {
			keys = append(keys, obj.key)
		}
	}
	slices.Sort(keys)
	return keys
}

// Only pre-sparse families may contain unregistered objects from before cpx
// tracked workspace references. New families can always use ordinary GC.
func legacyRegistryObject(key string) bool {
	kind, _, _ := strings.Cut(key, "/")
	switch kind {
	case "archives", "ports", "sources", "snapshots", "mirrors":
		return true
	}
	return false
}

func readLegacyInventory(root string) ([]string, error) {
	data, err := readRegular(root, legacyInventory)
	if err != nil {
		return nil, err
	}
	var keys []string
	if err := json.Unmarshal(data, &keys); err != nil {
		return nil, err
	}
	if keys == nil {
		return nil, fmt.Errorf("旧对象清单应为对象标识列表")
	}
	for _, key := range keys {
		if !validObjectReference(key) {
			return nil, fmt.Errorf("旧对象清单包含无效标识 %q", key)
		}
	}
	return keys, nil
}

func workspaceLock(workspace string) (objects []string, pending bool, err error) {
	_, err = os.Lstat(filepath.Join(workspace, ".cpx", "resolve-transaction.json"))
	if err == nil {
		return nil, true, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	data, err := readRegular(workspace, "cpx.lock")
	if err != nil {
		return nil, false, err
	}
	objects, err = lockObjects(data)
	return objects, false, err
}

func mirrorsFor(record workspaceRecord, objects []string) []string {
	var mirrors []string
	for digest, snapshots := range record.Mirrors {
		if slices.ContainsFunc(snapshots, func(snapshot string) bool { return slices.Contains(objects, snapshot) }) {
			mirrors = append(mirrors, "mirrors/"+digest)
		}
	}
	return mirrors
}

func (s *Store) currentReferences() (map[string]bool, error) {
	live := make(map[string]bool)
	dir := filepath.Join(s.cache, "current")
	entries, err := registryDirEntries(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".ref")
		if !ok || !isRegistryName(name) {
			continue
		}
		data, err := readRegular(dir, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("无法读取注册表 %s 的当前引用（%w）", name, err)
		}
		digest := strings.TrimSpace(string(data))
		if !validDigest(digest) {
			return nil, fmt.Errorf("注册表 %s 的当前引用无效", name)
		}
		live[snapshotObject(name, digest)] = true
	}
	return live, nil
}

func (s *Store) cachedObjects() ([]cachedObject, error) {
	var found []cachedObject
	add := func(key, dir string) error {
		entries, err := registryDirEntries(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			digest, detached := strings.CutPrefix(entry.Name(), collectedPrefix)
			if !entry.IsDir() || !validDigest(digest) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			found = append(found, cachedObject{key + "/" + digest, filepath.Join(dir, entry.Name()), info.ModTime(), detached})
		}
		return nil
	}
	for _, kind := range []string{"archives", "ports", "port-archives", "prebuilt", "proofs", "mirrors", "sdk"} {
		if err := add(kind, filepath.Join(s.cache, kind)); err != nil {
			return nil, err
		}
	}
	if _, err := registryDirEntries(filepath.Join(s.cache, "sources")); err != nil {
		return nil, err
	}
	for _, dir := range s.sourcePaths("") {
		if err := add("sources", dir); err != nil {
			return nil, err
		}
	}
	snapshotRoot := filepath.Join(s.cache, "snapshots")
	registries, err := registryDirEntries(snapshotRoot)
	if err != nil {
		return nil, err
	}
	for _, entry := range registries {
		if entry.IsDir() && isRegistryName(entry.Name()) {
			if err := add("snapshots/"+entry.Name(), filepath.Join(snapshotRoot, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	transient, err := s.downloadObjects()
	return append(found, transient...), err
}

func registryDirEntries(dir string) ([]fs.DirEntry, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("invalid registry directory %s", dir)
	}
	return os.ReadDir(dir)
}

func ensureRegistryDirectory(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid registry directory %s", dir)
	}
	return nil
}

func removeRegistryRecord(path string) error {
	if err := platform.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove registry metadata %s: %w", path, err)
	}
	return nil
}

func removeCollectedObject(key, path string) error {
	if strings.HasPrefix(key, "sources/") || strings.HasPrefix(key, "prebuilt/") || strings.HasPrefix(key, "sdk/") {
		return removeSourceObject(path)
	}
	return platform.RemoveAll(path)
}
