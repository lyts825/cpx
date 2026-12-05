package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

const darwinToolSandbox = "/usr/bin/sandbox-exec"

const darwinToolProfile = `(version 1)
(allow default)
(deny network*)
(deny system-socket)
(deny mach-lookup)
(deny mach-register)
(deny appleevent-send)
(deny lsopen)`

// RunToolCommand runs a compiler, linker or probe with inherited Seatbelt
// restrictions. Local files and child process execution remain available to
// the private toolchain.
func RunToolCommand(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cmd.Err != nil {
		return cmd.Err
	}
	if !filepath.IsAbs(cmd.Path) || len(cmd.Args) == 0 {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: macOS 工具需要绝对可执行文件路径")
	}
	if len(cmd.ExtraFiles) != 0 {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: macOS 工具不能继承额外文件描述符")
	}
	for _, stream := range []any{cmd.Stdin, cmd.Stdout, cmd.Stderr} {
		if file, ok := stream.(*os.File); ok {
			info, err := file.Stat()
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSocket != 0 {
				return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: macOS 工具不能继承套接字")
			}
		}
	}
	cmd.Args = append([]string{darwinToolSandbox, "-p", darwinToolProfile, cmd.Path}, cmd.Args[1:]...)
	cmd.Path = darwinToolSandbox
	err := RunCommand(ctx, cmd)
	if err != nil && ctx.Err() == nil {
		var status *exec.ExitError
		// sandbox-exec uses EX_OSERR (71) when the profile cannot be applied.
		if cmd.Process == nil || errors.As(err, &status) && status.ExitCode() == 71 {
			return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: 无法启动 macOS Seatbelt 工具进程: %w", err)
		}
	}
	return err
}
