//go:build !windows && !unix

package platform

import (
	"errors"
	"os/exec"
)

// PrivateDirectory 在无法确认目录私有性的宿主上返回不支持，避免调用方依赖未经验证的权限。
func PrivateDirectory(path string) error { return errors.ErrUnsupported }

// Detach 在缺少独立会话支持的宿主上保留默认启动属性。
func Detach(cmd *exec.Cmd) {}
