package bundle

import winapi "golang.org/x/sys/windows"

// systemSearchPath 从操作系统查询系统目录和 Windows 根目录，忽略调用方传入的 SystemRoot。
func systemSearchPath(_ string) string {
	// 避免从宿主 PATH 引入私有编译器或 DLL 目录。首项查询失败时保留空搜索路径。
	sys, err := winapi.GetSystemDirectory()
	if err != nil {
		return ""
	}
	root, err := winapi.GetSystemWindowsDirectory()
	if err != nil {
		return sys
	}
	return sys + ";" + root
}
