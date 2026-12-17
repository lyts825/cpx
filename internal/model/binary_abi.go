package model

import "fmt"

// BinaryABI 记录编译后的 SDK 组件与消费方需要核对的兼容条件，
// 包括目标平台、运行库、编译开关和可能影响标准库对象布局的宏。
type BinaryABI struct {
	Target      string            `json:"target"`
	Toolchain   string            `json:"toolchain_abi"`
	Runtime     string            `json:"cxx_runtime,omitempty"`
	CABI        bool              `json:"c_abi_boundary"`
	Linkage     string            `json:"linkage"`
	Exceptions  bool              `json:"exceptions"`
	RTTI        bool              `json:"rtti"`
	Sanitize    []string          `json:"sanitize,omitempty"`
	CXXStandard string            `json:"cxx_standard,omitempty"`
	STLMacros   map[string]string `json:"stl_macros,omitempty"`
	CRT         string            `json:"crt,omitempty"`
}

// PrebuiltMismatch 保留不兼容的组件、字段及两端的实际值，结构化诊断可直接展示差异。
type PrebuiltMismatch struct {
	Component string `json:"component"`
	Field     string `json:"field"`
	Expected  any    `json:"expected"`
	Actual    any    `json:"actual"`
}

// Error 使用固定错误码，便于命令行分类，同时保留可读的预期值与实际值。
func (e *PrebuiltMismatch) Error() string {
	return fmt.Sprintf("PREBUILT_INCOMPATIBLE: %s %s: expected %v, got %v", e.Component, e.Field, e.Expected, e.Actual)
}
