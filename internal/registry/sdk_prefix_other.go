//go:build !windows

package registry

import (
	"fmt"

	"kaede/internal/model"
)

// holdSDKPrefix 在非 Windows 宿主报告不支持句柄固定，SDK 的保护由常规封存和权限核验提供。
func holdSDKPrefix(*model.PrebuiltPackage) (func() error, error) {
	return nil, fmt.Errorf("SDK file pins are only used on Windows")
}
