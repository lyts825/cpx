package platform

import (
	"fmt"
	"os"
	"path/filepath"
)

// ShortDirectory 在暂存区内部为工作目录创建短路径。目标必须位于会话根内，
// 别名必须位于 work 下并由调用方随该次操作的状态一起清理。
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
