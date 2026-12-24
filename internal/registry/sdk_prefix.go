package registry

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"kaede/internal/model"
	"kaede/internal/sdk"
)

// OpenSDKPrefix 在当前缓存中隔离并验证本地 SDK。
// Windows 上还需成功保留文件句柄并登记释放操作，才能将包标记为不可变。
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

// verifySDKSealed 遍历缓存中的 SDK，逐项核对受保护模式，拒绝链接和非常规文件。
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

// verifyPinnedSDK 取得保护句柄后重新检查文件摘要和总数，
// 检测初次验证与实际固定目录之间的内容变化。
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
