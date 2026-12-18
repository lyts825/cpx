package platform

import (
	"errors"
	"os/exec"
	"path/filepath"
)

// PrepareProcessPaths 调整启动时使用的工作目录和可执行文件路径，
// 保留编译输入输出参数的绝对路径。调用方应在进程结束后调用非空清理函数。
func PrepareProcessPaths(cmd *exec.Cmd, toolRoot string) (func() error, error) {
	dir, closeDir, err := ShortProcessPath(cmd.Dir, filepath.Dir(cmd.Dir))
	if err != nil {
		return nil, err
	}
	path, closePath, err := executableProcessPath(cmd.Path, toolRoot)
	if err != nil {
		if closeDir != nil {
			err = errors.Join(err, closeDir())
		}
		return nil, err
	}
	// 仅在调用方沿用可执行文件路径作为 argv[0] 时同步替换，保留显式指定的程序名。
	if len(cmd.Args) != 0 && cmd.Args[0] == cmd.Path {
		cmd.Args[0] = path
	}
	cmd.Dir, cmd.Path = dir, path
	if closeDir == nil {
		return closePath, nil
	}
	if closePath == nil {
		return closeDir, nil
	}
	return func() error { return errors.Join(closePath(), closeDir()) }, nil
}
