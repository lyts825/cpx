package model

import (
	"fmt"
	"path"
	"strings"
)

// The table embeds data in a binary. The existing array still copies files
// to the distribution directory, without changing the source of the program.
type EmbeddedAssets struct {
	Files       []string `toml:"files"`
	Compression string   `toml:"compression"`
}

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

// Validate reports whether the declaration uses portable, relative paths.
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

// Glob reports whether From contains a wildcard component.
func (a Asset) Glob() bool { return strings.ContainsAny(a.From, "*?[") }

// ValidateAssetFile validates a concrete name after glob expansion.
func ValidateAssetFile(value string) error {
	return validateAssetPath(value, false)
}

// ValidateAssetDestination checks a file or directory in the published layout.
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

func validateAssetPath(value string, glob bool) error {
	if err := validatePath(value, glob, false); err != nil {
		return err
	}
	if value == "." || path.Clean(value) != value {
		return fmt.Errorf("expected a clean relative asset path, got %q", value)
	}
	for part := range strings.SplitSeq(value, "/") {
		if strings.EqualFold(part, ".cpx") || strings.EqualFold(part, ".git") {
			return fmt.Errorf("asset path %q enters a reserved directory", value)
		}
	}
	return nil
}
