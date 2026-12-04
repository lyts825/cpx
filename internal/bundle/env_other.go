//go:build !windows

package bundle

import "strings"

// A foreign Windows environment can be inspected on a Unix host. No Windows
// process is started there.
func systemSearchPath(root string) string {
	root = strings.TrimRight(root, `\/`)
	if len(root) < 3 || root[1] != ':' || root[2] != '\\' || strings.ContainsAny(root, ";\x00\"") {
		return ""
	}
	return root + `\System32;` + root
}
