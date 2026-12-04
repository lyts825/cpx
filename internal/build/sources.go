package build

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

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
	case ".cc", ".cpp", ".cxx", ".c++", ".cp":
		return "c++"
	default:
		return ""
	}
}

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
				return matchGlob(pattern, parts)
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

func packageRelative(value string) bool {
	cleaned := path.Clean(filepath.ToSlash(value))
	return value != "" && !filepath.IsAbs(value) && filepath.VolumeName(value) == "" && cleaned != ".." && !strings.HasPrefix(cleaned, "../") && !strings.ContainsAny(value, "\\:\x00")
}

func sourceGlob(pattern string) ([]string, error) {
	parts := strings.Split(pattern, "/")
	for _, part := range parts {
		if _, err := path.Match(part, ""); err != nil {
			return nil, fmt.Errorf("invalid source glob %q: %w", pattern, err)
		}
	}
	return parts, nil
}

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
			if file != base && (entry.Name() == ".cpx" || entry.Name() == ".git") {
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
		if matchGlob(parts[prefix:], strings.Split(filepath.ToSlash(rel), "/")) {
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

func matchGlob(pattern, file []string) bool {
	for len(pattern) > 0 {
		part := pattern[0]
		pattern = pattern[1:]
		if part == "**" {
			for i := 0; i <= len(file); i++ {
				if matchGlob(pattern, file[i:]) {
					return true
				}
			}
			return false
		}
		if len(file) == 0 {
			return false
		}
		if ok, _ := path.Match(part, file[0]); !ok {
			return false
		}
		file = file[1:]
	}
	return len(file) == 0
}
