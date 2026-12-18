package platform

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// PrivateDirectory 为当前用户创建私有目录。已有目录只验证所有者和访问控制表，
// 保留原有权限。父目录应由用户控制或为系统临时目录。
func PrivateDirectory(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sid := user.User.Sid
	if err := mkdirPrivateWindowsToolDir(path, sid); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return err
	}
	dir, err := openOwnedWindowsToolDir(path, sid, true)
	if err != nil {
		return err
	}
	return windows.CloseHandle(dir)
}

// Detach 以隐藏窗口、无控制台和独立进程组的方式启动后台子进程。
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP}
}
