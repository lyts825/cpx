package platform

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// CanonicalPath 从已打开的文件句柄取得最终路径，
// 并将扩展长度路径和 UNC 路径还原为常规写法。
func CanonicalPath(name string) (string, error) {
	file, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	// 挂载路径可能可以正常打开，但逐级解析祖先目录中的重解析数据却找不到目标。
	// 查询句柄可直接取得系统实际打开的位置。
	var initial [256]uint16
	buffer := initial[:]
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], uint32(len(buffer)), 0)
		if err != nil {
			return "", err
		}
		if int(n) >= len(buffer) {
			buffer = make([]uint16, n+1)
			continue
		}
		resolved := windows.UTF16ToString(buffer[:n])
		if tail, ok := strings.CutPrefix(resolved, `\\?\UNC\`); ok {
			resolved = `\\` + tail
		} else {
			resolved = strings.TrimPrefix(resolved, `\\?\`)
		}
		return filepath.Clean(resolved), nil
	}
}
