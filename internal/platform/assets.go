package platform

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

// AssetPathInfo rejects links and irregular files in a package asset path.
func AssetPathInfo(root *os.Root, name string, directory bool) (fs.FileInfo, error) {
	parts := strings.Split(name, "/")
	var info fs.FileInfo
	for i := range parts {
		current := strings.Join(parts[:i+1], "/")
		var err error
		info, err = root.Lstat(current)
		if err != nil {
			return nil, err
		}
		want := os.FileMode(0)
		if directory || i < len(parts)-1 {
			want = os.ModeDir
		}
		if info.Mode().Type() != want {
			return nil, fmt.Errorf("bundle asset path %q must use ordinary directories and files", current)
		}
	}
	return info, nil
}

// AssetMatches walks only relevant parts of the tree. Root.FS confines the
// traversal even when a package changes while its assets are being read.
func AssetMatches(ctx context.Context, root *os.Root, patternPath string) (names []string, prefix string, err error) {
	if !strings.ContainsAny(patternPath, "*?[") {
		return []string{patternPath}, path.Dir(patternPath), nil
	}
	parts := strings.Split(patternPath, "/")
	firstGlob := 0
	for !strings.ContainsAny(parts[firstGlob], "*?[") {
		firstGlob++
	}
	prefix = path.Join(parts[:firstGlob]...)
	if prefix == "" {
		prefix = "."
	} else if _, err := AssetPathInfo(root, prefix, true); err != nil {
		return nil, "", err
	}
	pattern := parts[firstGlob:]
	err = fs.WalkDir(root.FS(), prefix, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == prefix {
			if !entry.IsDir() {
				return fmt.Errorf("bundle asset glob root %q must be an ordinary directory", name)
			}
			return nil
		}
		if strings.EqualFold(entry.Name(), ".git") || strings.EqualFold(entry.Name(), ".cpx") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		relative := name
		if prefix != "." {
			relative = strings.TrimPrefix(name, prefix+"/")
		}
		components := strings.Split(relative, "/")
		if entry.IsDir() || entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			reachable := false
			for i := 1; i <= len(pattern); i++ {
				if MatchPathGlob(pattern[:i], components) {
					reachable = true
					break
				}
			}
			if entry.Type() != os.ModeDir {
				if reachable {
					return fmt.Errorf("bundle asset glob encounters a link or irregular entry %q", name)
				}
				return nil
			}
			if !reachable {
				return fs.SkipDir
			}
			return nil
		}
		if MatchPathGlob(pattern, components) {
			if !entry.Type().IsRegular() {
				return fmt.Errorf("bundle asset %q must be an ordinary file", name)
			}
			names = append(names, name)
		}
		return nil
	})
	if err == nil && len(names) == 0 {
		err = fmt.Errorf("bundle asset glob %q matched no files", patternPath)
	}
	return names, prefix, err
}
