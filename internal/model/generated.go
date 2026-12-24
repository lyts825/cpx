package model

import (
	"fmt"
	"io/fs"
	"strings"
)

// validateHeaderMap 逐级登记公开头文件别名。除了同名文件，
// 还需拒绝目录大小写冲突和文件占用父目录的情况。
func validateHeaderMap(headers map[string]string) error {
	type entry struct {
		name string
		file bool
	}
	paths := make(map[string]entry)
	for _, alias := range sortedKeys(headers) {
		if err := validateGeneratedPath(alias); err != nil {
			return fmt.Errorf("public-header-map alias: %w", err)
		}
		if err := validateGeneratedPath(headers[alias]); err != nil {
			return fmt.Errorf("public-header-map %q source: %w", alias, err)
		}
		var prefix string
		for i, segment := range strings.Split(alias, "/") {
			if i != 0 {
				prefix += "/"
			}
			prefix += segment
			current := entry{prefix, prefix == alias}
			key := strings.ToLower(prefix)
			if prior, exists := paths[key]; exists && prior != current {
				return fmt.Errorf("public-header-map path %q conflicts with %q", prefix, prior.name)
			}
			paths[key] = current
		}
	}
	return nil
}

// validateSynthesis 检查合成翻译单元的库类型、唯一名称、语言、私有宏和头文件列表，
// 确保每个单元至少有一个可包含的文件。
func validateSynthesis(kind string, units []Synthesis) error {
	if len(units) == 0 {
		return nil
	}
	if kind != "staticlib" && kind != "lib" {
		return fmt.Errorf("synthesize requires a static library target")
	}
	names := make(map[string]bool, len(units))
	for i, u := range units {
		key := strings.ToLower(u.Name)
		if !ValidName(u.Name) || names[key] {
			return fmt.Errorf("synthesize[%d]: invalid or repeated name %q", i, u.Name)
		}
		names[key] = true
		if u.Language != "c" && u.Language != "c++" {
			return fmt.Errorf("synthesize[%d]: language must be c or c++", i)
		}
		if err := validateDefines("defines", u.Defines); err != nil {
			return fmt.Errorf("synthesize[%d]: %w", i, err)
		}
		if len(u.Includes) == 0 {
			return fmt.Errorf("synthesize[%d]: at least one include is required", i)
		}
		for _, header := range u.Includes {
			if err := validateGeneratedPath(header); err != nil {
				return fmt.Errorf("synthesize[%d] includes: %w", i, err)
			}
		}
	}
	return nil
}

// validateGeneratedPath 限制生成路径使用规范的相对文件名，
// 任何路径分量都不能指向 .cpx 或 .git。
func validateGeneratedPath(name string) error {
	if !fs.ValidPath(name) || name == "." {
		return fmt.Errorf("expected a portable relative file path, got %q", name)
	}
	if err := validatePath(name, false, false); err != nil {
		return err
	}
	for segment := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(segment, ".kaede") || strings.EqualFold(segment, ".git") {
			return fmt.Errorf("reserved path %q", name)
		}
	}
	return nil
}
