//go:build !windows

package platform

import (
	"errors"
	"os"
)

// renameFile 按宿主系统的重命名语义在同一文件系统中切换路径。
func renameFile(from, to string) error {
	return os.Rename(from, to)
}

// publishNewFile 用硬链接原子地创建目标名称，已有目标会使操作失败。暂存名称由调用方清理。
func publishNewFile(from, to string) error {
	return os.Link(from, to)
}

// publishDirectoryStage 在调用方持有目标锁的前提下，将暂存目录重命名到最终位置。
func publishDirectoryStage(from, to string) error {
	return rename(from, to)
}

// syncDirectory 同步文件名或目录项变更，关闭句柄时的错误也一并返回。
func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// retryableFileError 非 Windows 平台直接报告文件操作错误，
// 不套用 Windows 的共享冲突重试规则。
func retryableFileError(error) bool {
	return false
}
