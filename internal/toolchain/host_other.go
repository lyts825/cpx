//go:build !linux && !windows

package toolchain

func checkHost(*index) error {
	return nil
}
