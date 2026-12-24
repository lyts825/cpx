package platform

import (
	"os"
	"path/filepath"
	"runtime"
)

// DefaultCacheDir 用用户缓存目录定位 cpx。Windows 的 LocalAppData 可能由目录联接重定向，
// 尽量解析父目录以让暂存和发布位于同一卷，保留 cpx 条目本身供后续链接检查。
func DefaultCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		if real, err := CanonicalPath(base); err == nil && filepath.IsAbs(real) {
			base = real
		}
	}
	return filepath.Join(base, ".kaede"), nil
}
