package platform

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	purgeStageName  = ".cpx-purge-v1"
	purgeMarkerName = ".cpx-cache-purge-v1.owner"
)

type purgeEntry struct {
	name string
	dir  bool
}

type purgePlan struct {
	live, detached []purgeEntry
	legacy, staged bool
}

type purgeFileLease struct {
	close, remove func() error
}

// PurgeCache empties an existing cache while preserving its directory. It
// coordinates with both current readers and readers using the 0.2.0 lock file.
// remove deletes an already detached cache directory, including sealed sources.
func PurgeCache(ctx context.Context, cacheDir string, dryRun bool, remove func(string) error) (count int, busy bool, resultErr error) {
	root, exists, err := purgeRoot(cacheDir)
	if err != nil || !exists {
		return 0, false, err
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	admit, acquired, err := TryDirectoryLease(root)
	if err != nil || !acquired {
		return 0, err == nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, admit()) }()
	plan, err := inspectPurge(root)
	if err != nil {
		return 0, false, err
	}
	if !plan.legacy && !plan.staged && len(plan.live) == 0 {
		return 0, false, nil
	}
	if !dryRun && remove == nil {
		return 0, false, errors.New("cache directory remover is missing")
	}
	hadLegacy := plan.legacy
	if !hadLegacy {
		if err := plan.validate(root); err != nil {
			return 0, false, err
		}
	}
	lease, busy, err := tryPurgeFileLease(filepath.Join(root, cacheLeaseName), dryRun)
	if err != nil || busy {
		return 0, busy, err
	}
	if lease != nil {
		defer func() { resultErr = errors.Join(resultErr, lease.close()) }()
	}
	// An older cpx can change the cache between the read-only preflight and
	// acquisition of its lock. Recheck while holding both forms of exclusion.
	plan, err = inspectPurge(root)
	if err != nil {
		return 0, false, err
	}
	if err := plan.validate(root); err != nil {
		return 0, false, err
	}
	count = len(plan.live) + len(plan.detached)
	if hadLegacy {
		count++
	}
	if dryRun {
		return count, false, nil
	}
	stage := filepath.Join(root, purgeStageName)
	if plan.staged {
		if err := clearPurgeStage(ctx, stage, plan.detached, remove); err != nil {
			return 0, false, err
		}
	}
	if len(plan.live) != 0 {
		if err := detachCacheEntries(ctx, root, stage, plan.live); err != nil {
			return 0, false, err
		}
		if err := clearPurgeStage(ctx, stage, plan.live, remove); err != nil {
			return 0, false, err
		}
	}
	// A 0.2.0 reader may enter a new generation after this unlink. All of
	// the old contents must already be gone before we allow it to do so.
	if err := lease.remove(); err != nil {
		return 0, false, err
	}
	return count, false, nil
}

func (p purgePlan) validate(root string) error {
	if err := validateNamespaces(root, p.live); err != nil {
		return err
	}
	return validateNamespaces(filepath.Join(root, purgeStageName), p.detached)
}

func purgeRoot(path string) (string, bool, error) {
	if path == "" {
		return "", false, errors.New("cache directory is empty")
	}
	root, err := filepath.Abs(path)
	if err != nil {
		return "", false, err
	}
	if filepath.Dir(root) == root {
		return "", false, fmt.Errorf("refusing to purge filesystem root %s", root)
	}
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return root, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !info.IsDir() || !plainPurgeEntry(root) {
		return "", false, fmt.Errorf("refusing to purge a linked or non-directory cache at %s", root)
	}
	home, _ := os.UserHomeDir()
	cache, _ := os.UserCacheDir()
	config, _ := os.UserConfigDir()
	protected := []string{home, cache, config, os.TempDir(), filepath.VolumeName(root) + string(filepath.Separator)}
	if runtime.GOOS == "windows" {
		for _, name := range []string{"SystemRoot", "ProgramFiles", "ProgramFiles(x86)", "ProgramData", "PUBLIC"} {
			protected = append(protected, os.Getenv(name))
		}
	} else {
		protected = append(protected, "/bin", "/dev", "/etc", "/home", "/opt", "/proc", "/run", "/sbin", "/sys", "/usr", "/var", "/Applications", "/Library", "/System", "/Users")
	}
	for _, dir := range protected {
		if dir != "" {
			if other, err := os.Stat(dir); err == nil && os.SameFile(info, other) {
				return "", false, fmt.Errorf("refusing to purge system or user directory %s", root)
			}
		}
	}
	return root, true, nil
}

func inspectPurge(root string) (purgePlan, error) {
	var plan purgePlan
	entries, err := os.ReadDir(root)
	if err != nil {
		return plan, err
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		switch purgeEntryName(entry.Name()) {
		case cacheLeaseName:
			if !entry.Type().IsRegular() || !plainPurgeEntry(path) {
				return plan, fmt.Errorf("unsafe cache lock %s", path)
			}
			plan.legacy = true
		case purgeStageName:
			if !entry.IsDir() || !plainPurgeEntry(path) {
				return plan, fmt.Errorf("unsafe cache purge stage %s", path)
			}
			plan.staged = true
			plan.detached, err = inspectPurgeStage(path)
			if err != nil {
				return plan, err
			}
		default:
			item, err := cachePurgeEntry(root, entry)
			if err != nil {
				return plan, err
			}
			plan.live = append(plan.live, item)
		}
	}
	return plan, nil
}

func inspectPurgeStage(dir string) ([]purgeEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	marker := filepath.Join(dir, purgeMarkerName)
	info, err := os.Lstat(marker)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 0 || !plainPurgeEntry(marker) {
		return nil, fmt.Errorf("unrecognized cache purge stage %s", dir)
	}
	var result []purgeEntry
	for _, entry := range entries {
		if purgeEntryName(entry.Name()) == purgeMarkerName {
			continue
		}
		item, err := cachePurgeEntry(dir, entry)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, nil
}

func cachePurgeEntry(root string, entry fs.DirEntry) (purgeEntry, error) {
	path := filepath.Join(root, entry.Name())
	if plainPurgeEntry(path) {
		switch purgeEntryName(entry.Name()) {
		case "actions", "action-cas", "discovery", "diagnostics", "leases", "registry", "toolchains", "tool-tmp", "zig",
			"variants", "envs", "msvc-toolchains":
			if entry.IsDir() {
				return purgeEntry{name: entry.Name(), dir: true}, nil
			}
		case "action-store.lock":
			if entry.Type().IsRegular() {
				return purgeEntry{name: entry.Name()}, nil
			}
		}
	}
	return purgeEntry{}, fmt.Errorf("refusing to purge unrecognized cache entry %s", path)
}

func validateNamespaces(root string, entries []purgeEntry) error {
	for _, entry := range entries {
		if !entry.dir {
			continue
		}
		dir := filepath.Join(root, entry.name)
		children, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, child := range children {
			path := filepath.Join(dir, child.Name())
			if !cacheNamespaceChild(purgeEntryName(entry.name), purgeEntryName(child.Name()), child) || !plainPurgeEntry(path) {
				return fmt.Errorf("refusing to purge unrecognized cache entry %s", path)
			}
		}
	}
	return nil
}

func cacheNamespaceChild(namespace, name string, child fs.DirEntry) bool {
	switch namespace {
	case "actions":
		return child.IsDir() && (name == "sha256" || name == "conflicts")
	case "action-cas", "discovery", "variants":
		return child.IsDir() && name == "sha256"
	case "envs":
		if !child.IsDir() {
			return child.Type().IsRegular() && (name == "registry.json" || name == "registry.lock")
		}
		key, found := strings.CutPrefix(name, "ephemeral-")
		return found && isHexCacheID(key, 16)
	case "diagnostics":
		return child.IsDir() && (name == "actions" || name == "quarantine")
	case "leases":
		return child.IsDir() && name == "actions"
	case "registry":
		if child.IsDir() {
			switch name {
			case "archives", "current", "downloads", "metadata", "mirrors", "port-archives", "ports", "prebuilt", "proofs", "sdk", "snapshots", "sources", "workspace-refs":
				return true
			}
			return false
		}
		id, temporary := strings.CutPrefix(name, ".cpx-write-")
		return child.Type().IsRegular() && (name == "legacy-objects.json" || name == "legacy-inventory.lock" ||
			temporary && id != "" && strings.Trim(id, "0123456789") == "")
	case "toolchains", "msvc-toolchains":
		id := strings.TrimSuffix(name, ".lock")
		if id == name && child.IsDir() {
			for _, suffix := range []string{".pending", ".previous", ".pruning"} {
				id = strings.TrimSuffix(id, suffix)
			}
			return isHexCacheID(id, 64)
		}
		return id != name && child.Type().IsRegular() && isHexCacheID(id, 64)
	case "zig":
		id := strings.TrimSuffix(name, ".pruning")
		return child.IsDir() && (isHexCacheID(id, 64) || isHexCacheID(id, 16))
	case "tool-tmp":
		return child.IsDir() || child.Type().IsRegular()
	default:
		return false
	}
}

func isHexCacheID(name string, size int) bool {
	return len(name) == size && strings.Trim(name, "0123456789abcdef") == ""
}

func purgeEntryName(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(name)
	}
	return name
}

func detachCacheEntries(ctx context.Context, root, stage string, entries []purgeEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Mkdir(stage, 0o700); err != nil {
		return err
	}
	marker, err := os.OpenFile(filepath.Join(stage, purgeMarkerName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(marker.Sync(), marker.Close(), syncDirectory(stage)); err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		from, to := filepath.Join(root, entry.name), filepath.Join(stage, entry.name)
		if entry.dir {
			if err := publishDirectoryStage(from, to); err != nil {
				return err
			}
			if err := syncRename(from, to); err != nil {
				return err
			}
		} else if err := Rename(from, to); err != nil {
			return err
		}
	}
	return nil
}

func clearPurgeStage(ctx context.Context, stage string, entries []purgeEntry, remove func(string) error) error {
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(stage, entry.name)
		if entry.dir {
			if err := remove(path); err != nil {
				return err
			}
		} else if err := Remove(path); err != nil {
			return err
		}
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cache purge entry remains at %s: %v", path, err)
		}
	}
	remaining, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	for _, entry := range remaining {
		if purgeEntryName(entry.Name()) != purgeMarkerName {
			return fmt.Errorf("unexpected entry %s in cache purge stage", filepath.Join(stage, entry.Name()))
		}
	}
	if err := Remove(filepath.Join(stage, purgeMarkerName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return Remove(stage)
}
