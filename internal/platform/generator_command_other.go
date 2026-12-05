//go:build !windows && !darwin && (!linux || (!amd64 && !arm64))

package platform

import (
	"context"
	"fmt"
	"runtime"
)

func openGeneratorSandbox(context.Context) (*generatorSandbox, error) {
	return nil, fmt.Errorf("native generator isolation is unavailable on %s/%s", runtime.GOOS, runtime.GOARCH)
}

func generatorRuntimeEnvironment(string) []string { return nil }
