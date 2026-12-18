// Package platform 封装 cpx 共用的宿主差异，
// 包括文件发布与恢复、跨进程租约、进程管理和受限工具执行。
package platform

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// WriteFile 先把完整字节写入目标旁的临时文件，再通过同卷重命名替换目标。
func WriteFile(path string, data []byte, mode fs.FileMode) error {
	return AtomicWrite(path, mode, func(out io.Writer) error {
		_, err := out.Write(data)
		return err
	})
}

// AtomicWrite 创建缺失的父目录，在目标所在目录中调用 write。
// 只有写入、设置权限、同步和关闭均成功后才发布新内容。
func AtomicWrite(path string, mode fs.FileMode, write func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeStagedFile(path, mode, write, Rename)
}

// CreateFile 仅在目标不存在时发布新文件。若发布后父目录同步失败，仍返回 created=true，
// 调用方不能仅凭错误认定目标未创建。
func CreateFile(path string, data []byte, mode fs.FileMode) (created bool, err error) {
	err = writeStagedFile(path, mode, func(out io.Writer) error {
		_, err := out.Write(data)
		return err
	}, func(from, to string) error {
		created, err = PublishNewFile(from, to)
		return err
	})
	return created, err
}

// PublishNewFile 将已同步并关闭的暂存文件发布到空闲路径。布尔值反映目标是否已经创建，
// 目录同步错误另行返回。
func PublishNewFile(stage, dest string) (published bool, err error) {
	if err := retryFileOperation(func() error { return publishNewFile(stage, dest) }); err != nil {
		return false, err
	}
	return true, syncDirectory(filepath.Dir(dest))
}

// writeStagedFile 统一执行暂存、同步和清理。
// 由 publish 决定是替换旧文件还是要求目标不存在，失败时也尝试清理临时名称。
func writeStagedFile(path string, mode fs.FileMode, write func(io.Writer) error, publish func(string, string) error) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".cpx-write-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer func() {
		_ = file.Close()
		_ = retryFileOperation(func() error { return os.Remove(temp) })
	}()
	if err := write(file); err != nil {
		return err
	}
	if err := file.Chmod(mode); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return publish(temp, path)
}

// Rename 通过同卷重命名发布文件或目录。移动成功后同步父目录仍可能出错，
// 因此错误不一定代表原路径还在。
func Rename(from, to string) error {
	if err := rename(from, to); err != nil {
		return err
	}
	return syncRename(from, to)
}

// rename 只执行带重试的重命名，让目录发布逻辑能区分移动失败和移动后的同步失败。
func rename(from, to string) error {
	return retryFileOperation(func() error { return renameFile(from, to) })
}

// syncRename 同目录移动只同步一次。跨目录移动则分别同步新增和移除条目的目录，
// 并保留双方错误。
func syncRename(from, to string) error {
	sourceDir, destinationDir := filepath.Dir(from), filepath.Dir(to)
	if sourceDir == destinationDir {
		return syncDirectory(destinationDir)
	}
	return errors.Join(syncDirectory(destinationDir), syncDirectory(sourceDir))
}

// Remove 删除一个文件或空目录，成功后同步父目录中的条目变更。
func Remove(path string) error {
	if err := retryFileOperation(func() error { return os.Remove(path) }); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

// RemoveAll 递归删除目录树，Windows 上遇到暂时的共享冲突时有限重试。
func RemoveAll(path string) error {
	return retryFileOperation(func() error { return os.RemoveAll(path) })
}

// RecoverDirectory 在目标锁内修复上次发布中断的状态。新目录已就位时清理旧备份，
// 只有备份时恢复原目录。返回值指示目标目录是否存在。
func RecoverDirectory(dest, backup string) (bool, error) {
	hasDest, err := DirectoryExists(dest)
	if err != nil {
		return false, err
	}
	hasBackup, err := DirectoryExists(backup)
	if err != nil || !hasBackup {
		return hasDest, err
	}
	if hasDest {
		return true, RemoveAll(backup)
	}
	return true, Rename(backup, dest)
}

// PublishNewDirectory 将已验证的暂存目录移到目标位置。
// 调用方应持有对应的目标锁并已确认目标不存在。
func PublishNewDirectory(stage, dest string) error {
	if err := syncDirectory(stage); err != nil {
		return err
	}
	if err := publishDirectoryStage(stage, dest); err != nil {
		return err
	}
	return syncRename(stage, dest)
}

// PublishDirectory 安装暂存目录，移动失败时保留或尝试恢复旧目录。
// 调用前需在同一把锁下用 RecoverDirectory 确认原目录状态。
func PublishDirectory(stage, dest, backup string, hasDest bool) error {
	return PublishDirectoryAnd(stage, dest, backup, hasDest, nil)
}

// PublishDirectoryAnd 保留旧目录，直至新目录就位且可选的 commit 成功。
// 调用方须在整个发布和回滚期间持有同一把目标锁。
func PublishDirectoryAnd(stage, dest, backup string, hasDest bool, commit func() error) error {
	restore := func(err error) error {
		if hasDest {
			if recoverErr := Rename(backup, dest); recoverErr != nil {
				return errors.Join(err, fmt.Errorf("restore previous directory from %s: %w", backup, recoverErr))
			}
		}
		return err
	}
	if err := syncDirectory(stage); err != nil {
		return err
	}
	if hasDest {
		if err := rename(dest, backup); err != nil {
			return err
		}
		if err := syncRename(dest, backup); err != nil {
			return restore(err)
		}
	}
	if err := publishDirectoryStage(stage, dest); err != nil {
		return restore(err)
	}
	// 此时新目录已占据目标路径。先撤回到暂存位置，再恢复备份，保留原错误以及回滚过程中的错误。
	revert := func(err error) error {
		if revertErr := rename(dest, stage); revertErr != nil {
			return errors.Join(err, fmt.Errorf("revert published directory %s: %w", dest, revertErr))
		}
		return restore(errors.Join(err, syncRename(dest, stage)))
	}
	if err := syncRename(stage, dest); err != nil {
		return revert(err)
	}
	if commit != nil {
		if err := commit(); err != nil {
			return revert(err)
		}
	}
	// Windows 上读者仍可能占用旧目录。新内容已经提交，备份清理可留给下次发布时的恢复步骤。
	_ = RemoveAll(backup)
	return nil
}

// DirectoryExists 只接受路径本身是目录的情况。缺失返回 false 和空错误，
// 链接及其他类型均视为异常。
func DirectoryExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("expected a local directory at %s", path)
	}
	return true, nil
}

// retryFileOperation 只对平台识别为暂时性的错误重试，等待时间从 15 毫秒开始逐次翻倍，
// 首次调用之外最多再试六次。
func retryFileOperation(operation func() error) error {
	const maxRetries = 6
	for attempt := 0; ; attempt++ {
		err := operation()
		if err == nil || attempt == maxRetries || !retryableFileError(err) {
			return err
		}
		time.Sleep(15 * time.Millisecond << attempt)
	}
}
