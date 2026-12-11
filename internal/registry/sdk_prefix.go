package registry

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"cpx/internal/model"
	"cpx/internal/sdk"
)

// OpenSDKPrefix verifies and isolates a local SDK using this store's cache.
func (s *Store) OpenSDKPrefix(prefix, expectedOwnerSHA string, hold func(func() error)) (*model.PrebuiltPackage, error) {
	pkg, err := sdk.OpenProtected(s.ctx, s.cache, prefix, expectedOwnerSHA, sdk.CacheProtection{
		Seal: sealSource, Verify: verifySDKSealed, Remove: RemoveCacheTree,
	})
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" {
		pkg.Immutable = true
	} else if hold != nil {
		release, err := holdSDKPrefix(pkg)
		if err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: SDK cache protection: %w", err)
		}
		hold(release)
		pkg.Immutable = true
	}
	return pkg, nil
}

func verifySDKSealed(directory string) error {
	return filepath.WalkDir(directory, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("invalid SDK cache entry %q", name)
		}
		return verifySourceProtection(name, info.Mode())
	})
}

func verifyPinnedSDK(pkg *model.PrebuiltPackage, root *os.File, pins *sourcePins) error {
	actual, err := pins.scanTree(root)
	if err != nil {
		return err
	}
	var count int
	for name, entry := range actual {
		if entry.Kind == directoryEntry {
			continue
		}
		count++
		if pkg.Files[name].SHA256 != entry.SHA256 {
			return fmt.Errorf("SDK cache file %q changed during pinning", name)
		}
	}
	if count != len(pkg.Files) {
		return fmt.Errorf("SDK cache file count changed during pinning")
	}
	return nil
}
