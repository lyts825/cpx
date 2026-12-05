package registry

import "fmt"

const PrebuiltSourceKind = "prebuilt"

// ArtifactReference pins the transport, expanded SDK tree and original receipt.
type ArtifactReference struct {
	Variant            string `toml:"variant" json:"variant"`
	SHA256             string `toml:"sha256" json:"sha256"`
	TreeSHA256         string `toml:"tree-sha256" json:"tree-sha256"`
	ReceiptSHA256      string `toml:"receipt-sha256" json:"receipt-sha256"`
	ReceiptProofSHA256 string `toml:"receipt-proof-sha256,omitempty" json:"receipt-proof-sha256,omitempty"`
}

func (a ArtifactReference) Validate() error {
	if !validDigest(a.Variant) || !validDigest(a.SHA256) || !validDigest(a.TreeSHA256) || !validDigest(a.ReceiptSHA256) ||
		a.ReceiptProofSHA256 != "" && !validDigest(a.ReceiptProofSHA256) {
		return fmt.Errorf("invalid locked prebuilt archive, tree or receipt SHA-256")
	}
	return nil
}
