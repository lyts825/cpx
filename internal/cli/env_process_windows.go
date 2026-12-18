package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// newEnvProcess 普通程序直接接收参数数组，批处理文件则通过 cmd.exe 执行。
// 逐项加引号前先拒绝可能触发变量展开或破坏引号边界的字符。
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
	// 对批处理显式构造命令行，禁用 AutoRun 和延迟变量展开，并由外层引号保护完整的脚本调用。
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: syscall.EscapeArg(comspec) + " /d /v:off /s /c \"" + strings.Join(quoted, " ") + "\""}
	return c, nil
}
