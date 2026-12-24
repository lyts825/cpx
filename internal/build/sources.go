package build

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/platform"
)

// sourceLanguage 由扩展名选择编译语言。先区分 .C、.S 和 .s，再处理不区分大小写的其他后缀。
func sourceLanguage(file string) string {
	ext := filepath.Ext(file)
	switch ext {
	case ".C":
		return "c++"
	case ".S":
		return "assembler-with-cpp"
	case ".s":
		return "assembler"
	}
	switch strings.ToLower(ext) {
	case ".c":
		return "c"
	case ".cc", ".cpp", ".cxx", ".c++", ".cp", ".cppm", ".ixx":
		return "c++"
	default:
		return ""
	}
}

// cxxLanguage 判断源文件是否需要 C++ 编译路径，汇编的预处理步骤不会使其成为 C++ 源文件。
func cxxLanguage(language string) bool {
	return language == "c++"
}

// includeDirs 按声明顺序解析并去重包含目录，每项都必须是包相对路径且指向已有目录。
func includeDirs(dir string, entries []string) ([]string, error) {
	var result []string
	for _, entry := range entries {
		if !packageRelative(entry) {
			return nil, fmt.Errorf("invalid include directory %q", entry)
		}
		location := filepath.Join(dir, filepath.FromSlash(entry))
		info, err := os.Stat(location)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%q is not an include directory", location)
		}
		result = append(result, location)
	}
	return unique(result), nil
}

// sourceFiles 展开显式文件和通配模式，再统一应用排除规则。每个包含模式都须有结果，
// 排除后也须保留至少一个源文件。最终按包相对路径排序，确保任务顺序可重复。
func sourceFiles(dir string, patterns, exclusions []string) ([]string, error) {
	if len(patterns) == 0 {
		return nil, fmt.Errorf("no sources specified")
	}
	var sources []string
	for _, pattern := range patterns {
		rel := filepath.ToSlash(pattern)
		if !packageRelative(rel) {
			return nil, fmt.Errorf("invalid source pattern %q", pattern)
		}
		rel = path.Clean(rel)
		if !strings.ContainsAny(rel, "*?[") {
			info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() || sourceLanguage(rel) == "" {
				return nil, fmt.Errorf("unsupported native source %q", pattern)
			}
			sources = append(sources, rel)
			continue
		}
		matches, err := expandSources(dir, rel)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("source pattern %q matched no native source files", pattern)
		}
		sources = append(sources, matches...)
	}
	sources = unique(sources)
	if len(exclusions) > 0 {
		var excluded [][]string
		for _, pattern := range exclusions {
			rel := filepath.ToSlash(pattern)
			if !packageRelative(rel) {
				return nil, fmt.Errorf("invalid source exclusion %q", pattern)
			}
			parts, err := sourceGlob(path.Clean(rel))
			if err != nil {
				return nil, err
			}
			excluded = append(excluded, parts)
		}
		sources = slices.DeleteFunc(sources, func(source string) bool {
			parts := strings.Split(source, "/")
			return slices.ContainsFunc(excluded, func(pattern []string) bool {
				return platform.MatchPathGlob(pattern, parts)
			})
		})
		if len(sources) == 0 {
			return nil, fmt.Errorf("no source files remain after exclusions")
		}
	}
	slices.Sort(sources)
	for i, source := range sources {
		sources[i] = filepath.Join(dir, filepath.FromSlash(source))
	}
	return sources, nil
}

// packageRelative 对路径做词法检查，拒绝卷名、绝对路径、越界的上级目录及不允许的分隔符。
func packageRelative(value string) bool {
	cleaned := path.Clean(filepath.ToSlash(value))
	return value != "" && !filepath.IsAbs(value) && filepath.VolumeName(value) == "" && cleaned != ".." && !strings.HasPrefix(cleaned, "../") && !strings.ContainsAny(value, "\\:\x00")
}

// sourceGlob 拆分模式并逐段检查语法，即使目录为空也能报告无效模式。
func sourceGlob(pattern string) ([]string, error) {
	parts := strings.Split(pattern, "/")
	for _, part := range parts {
		if _, err := path.Match(part, ""); err != nil {
			return nil, fmt.Errorf("invalid source glob %q: %w", pattern, err)
		}
	}
	return parts, nil
}

// expandSources 从首个通配符之前的固定目录开始遍历，跳过下层 .cpx 与 .git，
// 只接纳受支持的普通源文件。
func expandSources(dir, pattern string) ([]string, error) {
	parts, err := sourceGlob(pattern)
	if err != nil {
		return nil, err
	}
	prefix := 0
	for prefix < len(parts) && !strings.ContainsAny(parts[prefix], "*?[") {
		prefix++
	}
	base := filepath.Join(dir, filepath.FromSlash(strings.Join(parts[:prefix], "/")))
	var matches []string
	err = filepath.WalkDir(base, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if file != base && (entry.Name() == ".kaede" || entry.Name() == ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		if sourceLanguage(file) == "" {
			return nil
		}
		rel, err := filepath.Rel(base, file)
		if err != nil {
			return err
		}
		if platform.MatchPathGlob(parts[prefix:], strings.Split(filepath.ToSlash(rel), "/")) {
			info, err := os.Stat(file)
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				matches = append(matches, path.Join(strings.Join(parts[:prefix], "/"), filepath.ToSlash(rel)))
			}
		}
		return nil
	})
	return matches, err
}
