//go:build !windows && (!linux || (!amd64 && !arm64))

package platform

import (
	"context"
	"fmt"
	"runtime"
)

// openGeneratorSandbox 报告缺少原生生成器隔离支持的操作系统和架构，禁止退回到直接执行。
func openGeneratorSandbox(context.Context) (*generatorSandbox, error) {
	return nil, fmt.Errorf("native generator isolation is unavailable on %s/%s", runtime.GOOS, runtime.GOARCH)
}

// generatorRuntimeEnvironment 在不支持沙箱的宿主上不提供额外运行库环境。
func generatorRuntimeEnvironment(string) []string { return nil }
