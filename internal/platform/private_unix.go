//go:build unix

package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// PrivateDirectory 创建或核实仅当前有效用户可用的目录。
// 既有条目必须是本人所有、权限恰为 0700 的真实目录。
func PrivateDirectory(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0700 || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("expected a private, user-owned directory %s", path)
	}
	return nil
}

// Detach 让子进程建立独立会话，脱离调用方的控制终端。
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
