package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"kaede/internal/registry"
)

// packPortCommand 将配方、源码、预编译产物和签名选项交给稀疏仓库打包流程。
// 按实际生成的对象报告摘要和各变体的收据证据。
func packPortCommand(ctx context.Context, recipeDir string, o options, out io.Writer) error {
	destination := o.values["registry-dir"]
	if destination == "" {
		destination = os.Getenv("KAEDE_REGISTRY_DIR")
	}
	result, err := registry.PackPort(ctx, registry.PackOptions{
		Directory: recipeDir, RegistryDir: destination, RegistryName: o.values["registry-name"],
		Source: o.values["source"], ArtifactsDir: o.values["artifacts-dir"], SignKey: o.values["sign-key"],
	})
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, result)
	}
	var report strings.Builder
	fmt.Fprintf(&report, "%s/%s@%s#%d\n%s\n", result.Registry, result.Name, result.Version.Version, result.Revision, result.Path)
	for _, item := range [][2]string{
		{"archive-sha256", result.ArchiveSHA256}, {"source-tree-sha256", result.SourceTreeSHA256},
		{"patched-tree-sha256", result.PatchedTreeSHA256}, {"port-tree-sha256", result.PortTreeSHA256},
		{"port-archive-sha256", result.PortArchiveSHA256}, {"snapshot-sha256", result.SnapshotSHA256},
		{"index-sha256", result.IndexSHA256}, {"signing-key", result.SigningKey},
	} {
		if item[1] != "" {
			fmt.Fprintf(&report, "%s %s\n", item[0], item[1])
		}
	}
	for _, artifact := range result.Artifacts {
		fmt.Fprintf(&report, "artifact %s\n  sha256 %s\n  tree-sha256 %s\n  receipt-sha256 %s\n",
			artifact.Variant, artifact.SHA256, artifact.TreeSHA256, artifact.ReceiptSHA256)
		if artifact.ReceiptProofSHA256 != "" {
			fmt.Fprintf(&report, "  receipt-proof-sha256 %s\n", artifact.ReceiptProofSHA256)
		}
	}
	_, err = io.WriteString(out, report.String())
	return err
}
