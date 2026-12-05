package registry

import (
	"path/filepath"
	"strings"
)

// HTTP validators and interrupted transfers can always be reconstructed.
// Their lifetimes follow clean --cache --max-age, independently of a
// workspace's immutable port, archive and source pins.
func transientRegistryObject(key string) bool {
	return strings.HasPrefix(key, "metadata/") || strings.HasPrefix(key, "downloads/")
}

func (s *Store) downloadObjects() ([]cachedObject, error) {
	var found []cachedObject
	for _, kind := range []string{"metadata", "downloads/archives", "downloads/port-archives"} {
		dir := filepath.Join(s.cache, filepath.FromSlash(kind))
		entries, err := registryDirEntries(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name, detached := strings.CutPrefix(entry.Name(), collectedPrefix)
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
