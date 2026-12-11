package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func newEnvProcess(ctx context.Context, tool string, args []string) (*exec.Cmd, error) {
	ext := strings.ToLower(filepath.Ext(tool))
	if ext != ".bat" && ext != ".cmd" {
		return exec.CommandContext(ctx, tool, args...), nil
	}
	quoted := make([]string, 0, len(args)+1)
	for _, value := range append([]string{tool}, args...) {
		if strings.ContainsAny(value, "%\"\r\n") {
			return nil, usageError("批处理路径或参数包含 cmd 无法安全传递的字符")
		}
		quoted = append(quoted, "\""+value+"\"")
	}
	comspec := os.Getenv("COMSPEC")
	if comspec == "" {
		comspec = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	}
	c := exec.CommandContext(ctx, comspec)
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: syscall.EscapeArg(comspec) + " /d /v:off /s /c \"" + strings.Join(quoted, " ") + "\""}
	return c, nil
}
