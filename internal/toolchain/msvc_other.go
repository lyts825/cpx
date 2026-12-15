//go:build !windows

package toolchain

import (
	"context"
	"fmt"
	"path/filepath"
)

func openMSVC(context.Context, string) (*Tools, error) {
	return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: MSVC requires Windows x64")
}

func studioCandidates(context.Context) []Candidate { return nil }
func openStudio(ctx context.Context, cache string, _ Candidate, _ bool) (*Tools, error) {
	return openMSVC(ctx, cache)
}

func localToolDirs() []string {
	dirs := []string{"/usr/bin", "/usr/local/bin", "/bin"}
	for _, pattern := range []string{"/usr/lib/llvm-*/bin", "/opt/llvm*/bin", "/opt/gcc*/bin"} {
		matches, _ := filepath.Glob(pattern)
		dirs = append(dirs, matches...)
	}
	return dirs
}
