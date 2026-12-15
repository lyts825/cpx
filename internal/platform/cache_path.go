package platform

import (
	"os"
	"path/filepath"
	"runtime"
)

// DefaultCacheDir keeps staging and publication on the same Windows volume
// when LocalAppData is redirected through a junction. Resolve only the user
// cache parent, leaving the cpx entry itself subject to normal link checks.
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
	return filepath.Join(base, "cpx-team"), nil
}
