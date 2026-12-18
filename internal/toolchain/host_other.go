//go:build !linux && !windows

package toolchain

// checkHost 在其他宿主上不额外探测系统运行库。目标是否受支持由打开工具链的入口判断。
func checkHost(*index) error {
	return nil
}
