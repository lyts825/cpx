package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"kaede/internal/platform"
)

// errNoProject 区分未发现工程和发现工程后读取失败的情况，
// 只有前者可以继续尝试独立环境等入口。
var errNoProject = errors.New("未发现 kaede.toml")

// projectRoot 复用工作区发现规则，只返回共享清单和锁文件所在的根目录。
func projectRoot(start string) (string, error) {
	root, _, err := projectContext(start)
	return root, err
}

// projectContext 从目录或指定的 kaede.toml 向上查找工程根。最近的清单若属于上层工作区，
// 返回工作区根。只有未传 --project 时才推断成员包名，便于在子目录执行 add 等命令。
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
		if !info.Mode().IsRegular() || !strings.EqualFold(filepath.Base(dir), "kaede.toml") {
			return "", "", usageError("项目路径 %q 应指向目录或 kaede.toml", start)
		}
		dir = filepath.Dir(dir)
		// 文件名的大小写比较只是初筛，还要核实用户指定的文件与实际会打开的清单是同一个文件。
		canonical, err := os.Stat(filepath.Join(dir, "kaede.toml"))
		if err != nil {
			return "", "", err
		}
		if !os.SameFile(info, canonical) {
			return "", "", usageError("项目路径 %q 应指向 kaede.toml", start)
		}
	}

	var nearest string
	var nearestInfo os.FileInfo
	// 保留首次找到的工程作为候选，继续向上检查是否有清单将它明确列为成员，
	// 避免无关的上级工程截获请求。
	for current := dir; ; current = filepath.Dir(current) {
		manifest := filepath.Join(current, "kaede.toml")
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
				member = readPackageName(filepath.Join(nearest, "kaede.toml"))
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

// readPackageName 为默认成员选择读取包名，无法提取时返回空串，把完整清单诊断留给解析器。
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

// listsMember 判断上层工作区是否列出了当前工程。过滤不安全的相对路径后按目录身份比较，
// 避免仅凭路径字符串判定归属。
func listsMember(dir, file string, member os.FileInfo) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	// 这里只解析成员列表，选定工作区后由解析器结合工程上下文报告其他字段的问题。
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

// cacheDirectory 依次采用命令行参数、KAEDE_CACHE_DIR 或平台默认缓存目录，
// 并在交给后续阶段前转成绝对路径。
func cacheDirectory(value string) (string, error) {
	if value == "" {
		value = os.Getenv("KAEDE_CACHE_DIR")
	}
	if value == "" {
		base, err := platform.DefaultCacheDir()
		if err != nil {
			return "", fmt.Errorf("无法定位用户缓存，可用 --cache-dir 或 KAEDE_CACHE_DIR 指定目录: %w", err)
		}
		value = base
	}
	return filepath.Abs(value)
}
