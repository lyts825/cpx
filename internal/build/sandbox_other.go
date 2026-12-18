//go:build !windows

package build

import (
	"context"
	"io"
)

// nativeToolSandbox 在非 Windows 构建中保留统一的暂存区结构，无需维护 Windows 工具会话。
type nativeToolSandbox struct{}

// close 使共用的暂存区清理流程能够在没有 Windows 会话时直接结束。
func (*nativeToolSandbox) close() error { return nil }

// sandboxCommand 返回未处理，让执行器继续走当前平台的常规工具启动流程。
func (b executor) sandboxCommand(context.Context, string, string, []string, io.Writer, io.Writer) (bool, error) {
	return false, nil
}
