package registry

import (
	"path/filepath"
	"strings"
)

// downloadObjects 列出可重新获取的 HTTP 校验信息和未完成的下载，
// 供 clean --cache 按 --max-age 单独回收。锁文件只保护实际内容，不延长这些临时对象的寿命。
func (s *Store) downloadObjects() ([]cachedObject, error) {
	var found []cachedObject
	for _, kind := range []string{"metadata", "downloads/archives", "downloads/port-archives", "downloads/proofs"} {
		dir := filepath.Join(s.cache, filepath.FromSlash(kind))
		entries, err := registryDirEntries(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name, detached := strings.CutPrefix(entry.Name(), collectedPrefix)
			// 元数据是以摘要命名的 JSON 文件，续传状态则各占一个目录。
			// 两类对象都可能已在上次回收时改名。
			if kind == "metadata" {
				var ok bool
				name, ok = strings.CutSuffix(name, ".json")
				if !ok || !entry.Type().IsRegular() {
					continue
				}
			} else if !entry.IsDir() {
				continue
			}
			if !validDigest(name) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return nil, err
			}
			found = append(found, cachedObject{kind + "/" + name, filepath.Join(dir, entry.Name()), info.ModTime(), detached})
		}
	}
	return found, nil
}
