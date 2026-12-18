package actioncache

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// resolvePath 打开搜索路径并从句柄取得最终位置，和实际读取依赖时使用相同的路径解析方式。
func resolvePath(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return resolveOpenPath(file, nil)
}

// openDependency 保留已打开文件的句柄，供后续取得最终路径并校验文件身份。
func openDependency(path string) (*os.File, error) { return os.Open(path) }

// resolveOpenPath 从 Windows 句柄查询最终路径，按返回长度扩展缓冲区，
// 并还原本机及 UNC 路径前缀。
func resolveOpenPath(file *os.File, _ os.FileInfo) (string, error) {
	// 挂载路径上的目录联接可能与手动解析重解析数据的结果不同，应以实际打开的位置为准。
	var initial [256]uint16
	buffer := initial[:]
	for {
		size, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], uint32(len(buffer)), 0)
		if err != nil {
			return "", err
		}
		if int(size) >= len(buffer) {
			buffer = make([]uint16, size+1)
			continue
		}
		resolved := windows.UTF16ToString(buffer[:size])
		if tail, ok := strings.CutPrefix(resolved, "\\\\?\\UNC\\"); ok {
			resolved = "\\\\" + tail
		} else {
			resolved = strings.TrimPrefix(resolved, "\\\\?\\")
		}
		return filepath.Clean(resolved), nil
	}
}
