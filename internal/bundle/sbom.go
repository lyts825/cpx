package bundle

import (
	"context"
	"path"
	"sort"
	"strings"

	"cpx/internal/sbom"
)

func (c *closure) addSBOM(ctx context.Context, dir string, inventory *sbom.Inventory) error {
	if inventory == nil {
		return nil
	}
	output := sbom.Output{Name: path.Base(c.manifest.Entry), Purpose: "APPLICATION", Path: sbom.Filename,
		Mode: 0o644, ExcludedFiles: []string{"bundle.json"}}
	for _, file := range c.manifest.Files {
		output.Files = append(output.Files, sbom.File{Path: file.Path, SHA256: file.SHA256,
			LicenseNotice: strings.HasPrefix(file.Path, "licenses/")})
	}
	sum, err := inventory.Write(ctx, dir, output)
	if err != nil {
		return err
	}
	c.manifest.Files = append(c.manifest.Files, bundledFile{Path: output.Path, SHA256: sum})
	sort.Slice(c.manifest.Files, func(i, j int) bool {
		return c.target.key(c.manifest.Files[i].Path) < c.target.key(c.manifest.Files[j].Path)
	})
	return nil
}
