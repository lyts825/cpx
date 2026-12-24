package platform

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

// AssetPathInfo 从包根开始逐级执行 Lstat，拒绝路径中间的链接和非常规条目。
// 末级类型由 directory 决定，其余各级都必须是目录。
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

// AssetMatches 返回资源匹配清单和去除通配部分后的目录前缀。通配模式只遍历可能匹配的子树，
// Root.FS 将遍历限制在包内，即使读取期间包内容发生变化也一样。
func AssetMatches(ctx context.Context, root *os.Root, patternPath string) (names []string, prefix string, err error) {
	// 字面路径无需遍历，直接交给后续资源读取步骤检查。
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
		if strings.EqualFold(entry.Name(), ".git") || strings.EqualFold(entry.Name(), ".kaede") {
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
			// 目录能匹配任一模式前缀才值得继续下降。同样的判定也用于区分相关路径上的链接与无关条目。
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
