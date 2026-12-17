package model

// ComponentEvidence 记录组件的逻辑来源。
// 动作键还覆盖扫描发现的输入、生效配置和有序链接参数，
// 因此源码相同的两次构建也可能拥有不同的动作证据。
type ComponentEvidence struct {
	SourceID   string           `json:"source_id"`
	SourceTree string           `json:"source_tree_sha256,omitempty"`
	Patches    *SourcePatches   `json:"patches,omitempty"`
	Prebuilt   string           `json:"prebuilt_sha256,omitempty"`
	Actions    []ActionEvidence `json:"actions,omitempty"`
}

// ActionEvidence 将动作种类与缓存键配对，便于从组件追溯参与构建的具体动作。
type ActionEvidence struct {
	Kind string `json:"kind"`
	Key  string `json:"key"`
}
