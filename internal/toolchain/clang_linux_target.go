package toolchain

import (
	"path/filepath"
	"slices"
)

// linuxDriverDefaults 让 Windows 发行版中的原生 Clang 沿用 MinGW 的 AppContainer，
// 在其中交叉编译 Linux 目标。头文件和链接输入均取自固定的系统根目录。
func (t *Tools) linuxDriverDefaults() {
	sys := filepath.Join(t.Root, "sysroot")
	lib := filepath.Join(sys, "lib")
	t.ClangResourceDir = filepath.Join(t.Root, "lib", "clang", "23")
	t.Linker = filepath.Join(t.Root, "bin", "ld.lld.exe")
	driver := func(prefix []string, cxx bool) []string {
		flags := append(slices.Clone(prefix), "--sysroot="+sys, "-nostdinc", "-resource-dir="+t.ClangResourceDir, "-D__GLIBC_MINOR__=17", "-Wno-unused-command-line-argument")
		add := func(path string) { flags = append(flags, "-isystem", path) }
		// C++ 在 Clang 内建头文件和 glibc 头文件之前搜索 libc++ 与 libc++abi，
		// 并显式选择与目标库一致的 ABI。
		if cxx {
			flags = append(flags, "-D_LIBCPP_DISABLE_VISIBILITY_ANNOTATIONS", "-D_LIBCPP_HAS_NO_VENDOR_AVAILABILITY_ANNOTATIONS", "-D_LIBCXXABI_DISABLE_VISIBILITY_ANNOTATIONS", "-D_LIBCPP_PSTL_BACKEND_SERIAL", "-D_LIBCPP_ABI_VERSION=1", "-D_LIBCPP_ABI_NAMESPACE=__1", "-D_LIBCPP_HARDENING_MODE=_LIBCPP_HARDENING_MODE_NONE")
			add(filepath.Join(lib, "libcxx", "include"))
			add(filepath.Join(lib, "libcxxabi", "include"))
		}
		add(filepath.Join(t.ClangResourceDir, "include"))
		for _, dir := range []string{"x86_64-linux-gnu", "generic-glibc", "x86-linux-any", "any-linux-any"} {
			add(filepath.Join(lib, "libc", "include", dir))
		}
		add(filepath.Join(lib, "libunwind", "include"))
		return flags
	}
	t.CCArgs = driver(t.CCArgs, false)
	t.CXXArgs = driver(t.CXXArgs, true)
}

// LinuxLinkInputs 复现 Zig 面向 glibc 2.17 的链接输入顺序。
// 这里的 glibc 共享对象只提供链接期符号，不能随应用分发。
func (t *Tools) LinuxLinkInputs(shared, staticCXX bool) []string {
	flags := []string{"-nostdlib", "-Wl,--as-needed", "-Wl,--allow-shlib-undefined", "-Wl,--build-id=none"}
	add := func(names ...string) {
		for _, name := range names {
			flags = append(flags, filepath.Join(t.Root, "sysroot", "lib", name))
		}
	}
	// 只有可执行文件需要指定动态加载器和进程启动对象，构建共享库时省略这两项。
	if !shared {
		flags = append(flags, "-no-pie", "-Wl,--dynamic-linker=/lib64/ld-linux-x86-64.so.2")
		add("crt1.o")
	}
	if staticCXX {
		add("libc++abi.a", "libc++.a", "libunwind.a")
	}
	add("libm.so.6", "libpthread.so.0", "libc.so.6", "libdl.so.2", "librt.so.1", "libld.so.2", "libutil.so.1", "libresolv.so.2", "libc_nonshared.a", "libcompiler_rt.a")
	return flags
}
