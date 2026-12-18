//go:build linux || dragonfly || freebsd || illumos || netbsd || openbsd

package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// tryLockFile 打开并尝试锁定文件。成功时保留描述符直到调用方关闭，
// 竞争或出错时立即关闭并保留清理错误。
func tryLockFile(path string, mode LeaseMode, flags int) (func() error, bool, error) {
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, false, err
	}
	acquired, err := tryFlock(int(file.Fd()), mode)
	if acquired {
		return file.Close, true, nil
	}
	// 部分 NFS 实现要求独占 flock 使用可写描述符。本地仍优先沿用只读打开，
	// 只有出现相应错误且所有者具备读写权限时才改用读写模式重试。
	if mode == ExclusiveLease && flags&os.O_RDWR == 0 && (errors.Is(err, unix.EIO) || errors.Is(err, unix.EBADF)) {
		if info, statErr := file.Stat(); statErr == nil && info.Mode().Perm()&0o600 == 0o600 {
			if err := file.Close(); err != nil {
				return nil, false, err
			}
			return tryLockFile(path, mode, flags|os.O_RDWR)
		}
	}
	if err != nil {
		err = &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return nil, false, errors.Join(err, file.Close())
}

// tryFlock 非阻塞地请求共享或独占锁。系统调用被信号中断时重试，
// 锁已被占用时返回 false 和空错误。
func tryFlock(fd int, mode LeaseMode) (bool, error) {
	flags := unix.LOCK_SH | unix.LOCK_NB
	if mode == ExclusiveLease {
		flags = unix.LOCK_EX | unix.LOCK_NB
	}
	for {
		err := unix.Flock(fd, flags)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EWOULDBLOCK) {
			return false, nil
		}
		return err == nil, err
	}
}
