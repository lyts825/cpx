package toolchain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"cpx/internal/platform"
)

// ZigCacheDir identifies the Zig cache owned by this toolchain's lease.
func (tools *Tools) ZigCacheDir(cacheDir string) string {
	identity := tools.ID
	if !validDigest(identity) {
		hash := sha256.Sum256([]byte(identity))
		identity = hex.EncodeToString(hash[:])
	}
	return filepath.Join(cacheDir, "zig", identity)
}

// Prune collects expired toolchains and Zig directories while holding the same
// exclusive leases used by installation. Legacy directories remain intact
// because older cpx processes do not hold a lease throughout the build.
func Prune(cacheDir string, cutoff time.Time, dryRun bool) (string, error) {
	return PruneWithProtected(cacheDir, cutoff, dryRun, nil)
}

func PruneWithProtected(cacheDir string, cutoff time.Time, dryRun bool, protected map[string]bool) (string, error) {
	if cacheDir == "" {
		return "", errors.New("toolchain cache path is empty")
	}
	toolBase, zigBase := filepath.Join(cacheDir, "toolchains"), filepath.Join(cacheDir, "zig")
	identities := make(map[string]bool)
	legacy := 0
	for _, base := range []string{toolBase, zigBase} {
		exists, err := platform.DirectoryExists(base)
		if err != nil {
			return "", err
		}
		if !exists {
			continue
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			identity := strings.TrimSuffix(entry.Name(), ".pruning")
			if validDigest(identity) {
				identities[identity] = true
			} else if base == zigBase && len(identity) == 16 && strings.Trim(identity, "0123456789abcdef") == "" {
				legacy++
			}
		}
	}
	var result pruneResult
	var failures error
	for _, identity := range slices.Sorted(maps.Keys(identities)) {
		if protected[identity] {
			continue
		}
		if identity == bundleSHA256 || identity == crossRelease.digest {
			result.current++
			continue
		}
		tools := filepath.Join(toolBase, identity)
		zig := filepath.Join(zigBase, identity)
		if err := result.pruneIdentity(tools, zig, identity, cutoff, dryRun); err != nil {
			failures = errors.Join(failures, fmt.Errorf("prune toolchain %s: %w", identity, err))
		}
	}
	action := "已回收"
	if dryRun {
		action = "预计回收"
	}
	report := fmt.Sprintf("%s工具链 %d、Zig 缓存 %d。保留当前发行 %d、活动租约 %d、未声明构建租约的旧目录 %d。",
		action, result.tools, result.zig, result.current, result.active, result.legacy+legacy)
	return report, failures
}

type pruneResult struct {
	tools, zig, current, active, legacy int
}

func (r *pruneResult) pruneIdentity(tools, zig, identity string, cutoff time.Time, dry bool) error {
	lock := tools + ".lock"
	info, err := os.Lstat(lock)
	if errors.Is(err, os.ErrNotExist) {
		r.legacy++
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("lease path %s is not a regular file", lock)
	}
	release, acquired, err := platform.TryLeaseFile(lock, platform.ExclusiveLease)
	if err != nil {
		return err
	}
	if !acquired {
		r.active++
		return nil
	}
	defer release()

	hasTools, err := platform.DirectoryExists(tools)
	if err != nil {
		return err
	}
	if hasTools {
		if !published(tools, identity) || !marker(tools, leaseName, identity+"\n") {
			r.legacy++
			return nil
		}
		used, err := os.Stat(filepath.Join(tools, readyName))
		if err != nil {
			return err
		}
		if used.ModTime().Before(cutoff) {
			if err := removeDirectory(tools, dry); err != nil {
				return err
			}
			r.tools++
			hasTools = false
		}
	}
	if !hasTools {
		hasZig, err := platform.DirectoryExists(zig)
		if err != nil {
			return err
		}
		if hasZig {
			used, err := os.Stat(zig)
			if err != nil {
				return err
			}
			if used.ModTime().Before(cutoff) {
				if err := removeDirectory(zig, dry); err != nil {
					return err
				}
				r.zig++
			}
		}
	}
	if !dry {
		// The lease file remains stable even after collection. Unlinking it
		// could let concurrent processes hold different locks for one ID.
		return errors.Join(platform.RemoveAll(tools+".pruning"), platform.RemoveAll(zig+".pruning"))
	}
	return nil
}

func removeDirectory(directory string, dry bool) error {
	if dry {
		return nil
	}
	pending := directory + ".pruning"
	if err := platform.RemoveAll(pending); err != nil {
		return err
	}
	if err := platform.Rename(directory, pending); err != nil {
		return err
	}
	return platform.RemoveAll(pending)
}
