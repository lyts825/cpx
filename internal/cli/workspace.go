package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"cpx/internal/platform"
)

var errNoProject = errors.New("未发现 cpx.toml")

func projectRoot(start string) (string, error) {
	root, _, err := projectContext(start)
	return root, err
}

// projectContext locates the workspace root and, when invoked from inside a
// workspace member directory without an explicit --project override, identifies
// that member's package name so commands like `cpx add` work without -p.
func projectContext(start string) (string, string, error) {
	explicit := start != ""
	if start == "" {
		start = "."
	}
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() || !strings.EqualFold(filepath.Base(dir), "cpx.toml") {
			return "", "", usageError("项目路径 %q 应指向目录或 cpx.toml", start)
		}
		dir = filepath.Dir(dir)
		canonical, err := os.Stat(filepath.Join(dir, "cpx.toml"))
		if err != nil {
			return "", "", err
		}
		if !os.SameFile(info, canonical) {
			return "", "", usageError("项目路径 %q 应指向 cpx.toml", start)
		}
	}

	var nearest string
	var nearestInfo os.FileInfo
	for current := dir; ; current = filepath.Dir(current) {
		manifest := filepath.Join(current, "cpx.toml")
		info, err := os.Stat(manifest)
		if nearest == "" {
			switch {
			case errors.Is(err, os.ErrNotExist):
			case err != nil:
				return "", "", err
			case !info.Mode().IsRegular():
				return "", "", usageError("%q 应为普通清单文件", manifest)
			default:
				nearest = current
				nearestInfo, err = os.Stat(current)
				if err != nil {
					return "", "", err
				}
			}
		} else if err == nil && info.Mode().IsRegular() && listsMember(current, manifest, nearestInfo) {
			member := ""
			if !explicit {
				member = readPackageName(filepath.Join(nearest, "cpx.toml"))
			}
			return current, member, nil
		}
		if filepath.Dir(current) == current {
			break
		}
	}
	if nearest == "" {
		return "", "", fmt.Errorf("USAGE: 从 %q 向上查找时%w", dir, errNoProject)
	}
	return nearest, "", nil
}

func readPackageName(file string) string {
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	var doc struct {
		Package struct {
			Name string `toml:"name"`
		} `toml:"package"`
	}
	if err := toml.Unmarshal(data, &doc); err != nil {
		return ""
	}
	return doc.Package.Name
}

func listsMember(dir, file string, member os.FileInfo) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	// Discover membership independently of other fields. The resolver validates
	// the selected manifest and reports errors with the workspace context.
	var doc struct {
		Workspace struct {
			Members []string `toml:"members"`
		} `toml:"workspace"`
	}
	if err := toml.Unmarshal(data, &doc); err != nil {
		return false
	}
	for _, relative := range doc.Workspace.Members {
		if !filepath.IsLocal(relative) || strings.ContainsAny(relative, "\\:") || slices.Contains(strings.Split(relative, "/"), "..") {
			continue
		}
		path := filepath.Join(dir, filepath.FromSlash(relative))
		info, err := os.Stat(path)
		if err == nil && os.SameFile(info, member) {
			return true
		}
	}
	return false
}

func cacheDirectory(value string) (string, error) {
	if value == "" {
		value = os.Getenv("CPX_CACHE_DIR")
	}
	if value == "" {
		base, err := platform.DefaultCacheDir()
		if err != nil {
			return "", fmt.Errorf("无法定位用户缓存，可用 --cache-dir 或 CPX_CACHE_DIR 指定目录: %w", err)
		}
		value = base
	}
	return filepath.Abs(value)
}
