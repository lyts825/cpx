//go:build !windows

package bundle

import "strings"

// systemSearchPath 在非 Windows 宿主上仅供检查 Windows 目标的搜索路径，
// 不在该宿主启动 Windows 进程。
func systemSearchPath(root string) string {
	root = strings.TrimRight(root, `\/`)
	if len(root) < 3 || root[1] != ':' || root[2] != '\\' || strings.ContainsAny(root, ";\x00\"") {
		return ""
	}
	return root + `\System32;` + root
}
