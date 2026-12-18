package registry

import "fmt"

// PrebuiltSourceKind 标识直接消费预编译产物、无需展开源码的包来源。
const PrebuiltSourceKind = "prebuilt"

// ArtifactReference 同时固定构建变体、传输归档、展开后的 SDK 目录树和原始回执。
// 启用签名时还可绑定回执证明。
type ArtifactReference struct {
	Variant            string `toml:"variant" json:"variant"`
	SHA256             string `toml:"sha256" json:"sha256"`
	TreeSHA256         string `toml:"tree-sha256" json:"tree-sha256"`
	ReceiptSHA256      string `toml:"receipt-sha256" json:"receipt-sha256"`
	ReceiptProofSHA256 string `toml:"receipt-proof-sha256,omitempty" json:"receipt-proof-sha256,omitempty"`
}

// Validate 检查四个必需摘要的格式，并对非空的回执证明应用同一规则。
// 对象内容由获取流程另行核实。
func (a ArtifactReference) Validate() error {
	if !validDigest(a.Variant) || !validDigest(a.SHA256) || !validDigest(a.TreeSHA256) || !validDigest(a.ReceiptSHA256) ||
		a.ReceiptProofSHA256 != "" && !validDigest(a.ReceiptProofSHA256) {
		return fmt.Errorf("invalid locked prebuilt archive, tree or receipt SHA-256")
	}
	return nil
}
