package model

// ComponentEvidence contains only logical identities. The per-action keys
// cover discovered inputs, effective settings and ordered link arguments.
type ComponentEvidence struct {
	SourceID   string           `json:"source_id"`
	SourceTree string           `json:"source_tree_sha256,omitempty"`
	Patches    *SourcePatches   `json:"patches,omitempty"`
	Prebuilt   string           `json:"prebuilt_sha256,omitempty"`
	Actions    []ActionEvidence `json:"actions,omitempty"`
}

type ActionEvidence struct {
	Kind string `json:"kind"`
	Key  string `json:"key"`
}
