package model

import "fmt"

// BinaryABI is the compatibility contract of a compiled SDK component.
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

// PrebuiltMismatch describes a difference between a consumer and an SDK.
type PrebuiltMismatch struct {
	Component string `json:"component"`
	Field     string `json:"field"`
	Expected  any    `json:"expected"`
	Actual    any    `json:"actual"`
}

func (e *PrebuiltMismatch) Error() string {
	return fmt.Sprintf("PREBUILT_INCOMPATIBLE: %s %s: expected %v, got %v", e.Component, e.Field, e.Expected, e.Actual)
}
