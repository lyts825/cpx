package model

import (
	"fmt"
	"path"
	"strings"
)

// EmbeddedAssets 采用表形式声明编译期嵌入的数据。
// 原有的资源数组只负责把文件复制到分发目录。
type EmbeddedAssets struct {
	Files       []string `toml:"files"`
	Compression string   `toml:"compression"`
}

// validate 检查嵌入资源的压缩方式和非空匹配列表，实际匹配在确定包根目录后执行。
func (a EmbeddedAssets) validate() error {
	if len(a.Files) == 0 {
		return fmt.Errorf("assets.files requires at least one pattern")
	}
	if a.Compression != "" && a.Compression != "none" && a.Compression != "zstd" {
		return fmt.Errorf("assets.compression must be none or zstd")
	}
	for _, pattern := range a.Files {
		if err := validateAssetPath(pattern, true); err != nil {
			return fmt.Errorf("assets.files: %w", err)
		}
	}
	return nil
}

// decodeAssets 将路径简写和来源、目的地表转成统一列表。表形式必须指定目的地，
// 只有路径简写能隐式沿用原相对路径。
func decodeAssets(raw []any) ([]Asset, error) {
	var assets []Asset
	for i, item := range raw {
		var asset Asset
		switch item := item.(type) {
		case string:
			asset.From = item
		case map[string]any:
			if err := decodeTable(item, &asset); err != nil {
				return nil, fmt.Errorf("assets[%d]: %w", i, err)
			}
			if asset.To == "" {
				return nil, fmt.Errorf("assets[%d]: a table requires a nonempty to path", i)
			}
		default:
			return nil, fmt.Errorf("assets[%d]: expected a source path or a from/to table", i)
		}
		assets = append(assets, asset)
	}
	return assets, nil
}

// Validate 检查资源的来源和目的地。通配符可能选中多个文件，
// 显式重定向时必须以斜杠结尾，表示目的地是目录。
func (a Asset) Validate() error {
	if err := validateAssetPath(a.From, true); err != nil {
		return fmt.Errorf("from: %w", err)
	}
	if a.To == "" {
		if !a.Glob() {
			return ValidateAssetDestination(a.From)
		}
		return nil
	}
	if a.Glob() && !strings.HasSuffix(a.To, "/") {
		return fmt.Errorf("to: glob %q requires a directory ending in /", a.From)
	}
	return ValidateAssetDestination(strings.TrimSuffix(a.To, "/"))
}

// Glob 判断来源是否需要展开通配符，包含字符集模式的左方括号也算作模式起始符。
func (a Asset) Glob() bool { return strings.ContainsAny(a.From, "*?[") }

// ValidateAssetFile 对展开后得到的具体文件名再做一次检查，避免只验证声明中的模式。
func ValidateAssetFile(value string) error {
	return validateAssetPath(value, false)
}

// ValidateAssetDestination 检查分发目录内的目标路径。
// 第一级名称不能占用程序、运行库、许可证和清单的保留位置。
func ValidateAssetDestination(value string) error {
	if err := ValidateAssetFile(value); err != nil {
		return fmt.Errorf("to: %w", err)
	}
	first, _, _ := strings.Cut(strings.ToLower(value), "/")
	switch first {
	case "bin", "lib", "licenses", "bundle.json", "sbom.spdx.json":
		return fmt.Errorf("to: %q overlaps a reserved bundle path", value)
	}
	return nil
}

// validateAssetPath 限制资源使用规范的包内相对路径，并在任意层级排除版本库和构建状态目录。
func validateAssetPath(value string, glob bool) error {
	if err := validatePath(value, glob, false); err != nil {
		return err
	}
	if value == "." || path.Clean(value) != value {
		return fmt.Errorf("expected a clean relative asset path, got %q", value)
	}
	for part := range strings.SplitSeq(value, "/") {
		if strings.EqualFold(part, ".kaede") || strings.EqualFold(part, ".git") {
			return fmt.Errorf("asset path %q enters a reserved directory", value)
		}
	}
	return nil
}
