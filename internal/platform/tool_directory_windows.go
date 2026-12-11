package platform

import (
	"fmt"
	"os"
	"path/filepath"
)

// ShortDirectory creates a working-directory alias wholly inside the stage.
// The caller owns the alias under work and removes it with its action state.
func (s *WindowsToolSandbox) ShortDirectory(physical, alias string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.ctx.Err(); err != nil {
		return "", err
	}
	if !filepath.IsAbs(physical) || !filepath.IsAbs(alias) {
		return "", fmt.Errorf("Windows tool directory and alias must be absolute stage paths")
	}
	relative, err := filepath.Rel(s.Root, physical)
	if err != nil || !filepath.IsLocal(relative) {
		return "", fmt.Errorf("Windows tool directory %q is outside the stage", physical)
	}
	work := filepath.Join(s.Root, "work")
	aliasPath, err := filepath.Rel(work, alias)
	if err != nil || !filepath.IsLocal(aliasPath) || aliasPath == "." {
		return "", fmt.Errorf("Windows tool directory alias %q is outside the work area", alias)
	}
	short := filepath.Join(s.Drive, "work", aliasPath)
	if pathLength(short) >= maxProcessPath {
		return "", fmt.Errorf("Windows tool directory alias %q is too long", short)
	}
	for _, name := range []string{physical, filepath.Dir(alias)} {
		info, err := os.Lstat(name)
		if err != nil {
			return "", err
		}
		if info.Mode().Type() != os.ModeDir {
			return "", fmt.Errorf("Windows tool directory %q must be ordinary", name)
		}
	}
	if err := createDirectoryAlias(alias, filepath.Join(s.Drive, relative)); err != nil {
		return "", err
	}
	return short, nil
}
