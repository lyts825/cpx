//go:build !windows

package toolchain

import (
	"context"
	"fmt"
)

func openMSVC(context.Context, string) (*Tools, error) {
	return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: MSVC requires Windows x64")
}
