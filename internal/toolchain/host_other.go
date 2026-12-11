//go:build !darwin && !linux && !windows

package toolchain

func checkHost(*index) error {
	return nil
}
