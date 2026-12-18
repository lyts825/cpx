package platform

import "runtime"

// 统一使用完整目标三元组，区分 Windows 的两种 ABI 和 WASI 的两种线程模型。
const (
	MSVCTarget        = "x86_64-pc-windows-msvc"
	WindowsTarget     = "x86_64-w64-windows-gnu"
	LinuxTarget       = "x86_64-unknown-linux-gnu"
	WASITarget        = "wasm32-wasip1"
	WASIThreadsTarget = "wasm32-wasip1-threads"
)

// IsWASI 识别可由 WASI 运行时执行的单线程及多线程目标，与当前宿主平台无关。
func IsWASI(target string) bool {
	return target == WASITarget || target == WASIThreadsTarget
}

// WASILinkArgs 统一构建器和编译器代理使用的内存约束。两种目标都限制为最多 64 MiB，
// 线程目标还固定初始页数并导入、导出同一块内存。
func WASILinkArgs(target string) []string {
	switch target {
	case WASIThreadsTarget:
		return []string{"-Wl,--initial-memory=67108864", "-Wl,--max-memory=67108864", "-Wl,--import-memory", "-Wl,--export-memory"}
	case WASITarget:
		return []string{"-Wl,--max-memory=67108864"}
	}
	return nil
}

// HostTarget 返回受支持宿主的默认原生目标。Windows 默认选择 GNU ABI，
// 未支持的系统或架构返回空串。
func HostTarget() string {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "windows/amd64":
		return WindowsTarget
	case "linux/amd64":
		return LinuxTarget
	default:
		return ""
	}
}
