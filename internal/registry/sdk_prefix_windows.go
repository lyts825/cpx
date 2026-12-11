package registry

import "cpx/internal/model"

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
