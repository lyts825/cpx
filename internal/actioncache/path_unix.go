//go:build !windows

package actioncache

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// resolvePath 解析搜索根或链接指向的真实位置，供动作边界检查。
func resolvePath(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}

// openDependency 以非阻塞方式打开依赖，随后由调用方检查文件类型。
func openDependency(path string) (*os.File, error) {
	// 若普通文件被替换为命名管道，同步打开可能在检查类型之前就一直等待写入方。
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// resolveOpenPath 在 Linux 上优先通过已打开的描述符取得真实路径。
// 遇到删除标记时再次比对文件身份，以区分被删除的文件和名字恰好带有该后缀的文件。
func resolveOpenPath(file *os.File, opened os.FileInfo) (string, error) {
	if runtime.GOOS == "linux" {
		resolved, err := os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(file.Fd()), 10))
		if err == nil && filepath.IsAbs(resolved) {
			if strings.HasSuffix(resolved, " (deleted)") {
				info, err := os.Stat(resolved)
				if err != nil || !os.SameFile(info, opened) {
					return "", os.ErrNotExist
				}
			}
			return filepath.Clean(resolved), nil
		}
	}
	// 无法使用进程文件系统时按原路径解析链接，调用方还会在读取结束后检查路径与句柄是否一致。
	return resolvePath(file.Name())
}
