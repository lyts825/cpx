//go:build !kaede_registry

package registry

// embeddedRegistry 在未启用 kaede_registry 时保持为空，仓库选择逻辑据此跳过内置来源。
var embeddedRegistry string
