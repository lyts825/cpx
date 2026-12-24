package registry

import "kaede/internal/model"

// holdSDKPrefix 固定 SDK 根及其子项，核对权限和清单内容。任一步失败都关闭已获取的句柄，
// 成功后移交统一释放函数。
func holdSDKPrefix(pkg *model.PrebuiltPackage) (_ func() error, err error) {
	pins := new(sourcePins)
	defer func() {
		if err != nil {
			_ = pins.close()
		}
	}()
	root, attributes, err := pins.openEntry(0, pkg.Root, true)
	if err != nil {
		return nil, err
	}
	if _, err := verifyPinnedEntry(root, attributes); err != nil {
		return nil, err
	}
	if err := verifyPinnedSDK(pkg, root, pins); err != nil {
		return nil, err
	}
	return pins.close, nil
}
