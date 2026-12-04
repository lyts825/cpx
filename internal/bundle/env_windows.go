package bundle

import winapi "golang.org/x/sys/windows"

func systemSearchPath(_ string) string {
	// Query the OS directly so a caller's PATH or SystemRoot cannot nominate a
	// private compiler or DLL directory. An empty PATH fails closed on error.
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
