package platform

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// PrivateDirectory checks an existing directory instead of changing its ACL.
// Its parent must be controlled by the user or a system temporary directory.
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

func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP}
}
