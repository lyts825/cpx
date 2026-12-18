//go:build !windows

package toolchain

import (
	"context"
	"fmt"
	"path/filepath"
)

// openMSVC 在非 Windows 宿主明确报告缺少 MSVC 所需的平台资源。
func openMSVC(context.Context, string) (*Tools, error) {
	return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: MSVC requires Windows x64")
}

// studioCandidates 在非 Windows 宿主上不枚举 Visual Studio 安装。
func studioCandidates(context.Context) []Candidate { return nil }

// openStudio 对显式选择和修复请求返回与默认 MSVC 入口一致的平台错误。
func openStudio(ctx context.Context, cache string, _ Candidate, _ bool) (*Tools, error) {
	return openMSVC(ctx, cache)
}

// localToolDirs 补充常用系统目录和版本化 LLVM、GCC 安装位置，只展开有限的预设目录模式。
func localToolDirs() []string {
	dirs := []string{"/usr/bin", "/usr/local/bin", "/bin"}
	for _, pattern := range []string{"/usr/lib/llvm-*/bin", "/opt/llvm*/bin", "/opt/gcc*/bin"} {
		matches, _ := filepath.Glob(pattern)
		dirs = append(dirs, matches...)
	}
	return dirs
}
