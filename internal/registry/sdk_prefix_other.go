//go:build !windows

package registry

import (
	"fmt"

	"cpx/internal/model"
)

func holdSDKPrefix(*model.PrebuiltPackage) (func() error, error) {
	return nil, fmt.Errorf("SDK file pins are only used on Windows")
}
