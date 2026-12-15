package toolchain

import (
	"path/filepath"
	"slices"
)

// The Windows distribution uses its native Clang inside the same AppContainer
// as MinGW. All target headers and link inputs come from the pinned sysroot.
func (t *Tools) linuxDriverDefaults() {
	sys := filepath.Join(t.Root, "sysroot")
	lib := filepath.Join(sys, "lib")
	t.ClangResourceDir = filepath.Join(t.Root, "lib", "clang", "23")
	t.Linker = filepath.Join(t.Root, "bin", "ld.lld.exe")
	driver := func(prefix []string, cxx bool) []string {
		flags := append(slices.Clone(prefix), "--sysroot="+sys, "-nostdinc", "-resource-dir="+t.ClangResourceDir, "-D__GLIBC_MINOR__=17", "-Wno-unused-command-line-argument")
		add := func(path string) { flags = append(flags, "-isystem", path) }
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

// LinuxLinkInputs mirrors the Zig glibc 2.17 link, using target files only.
// The glibc shared objects are link-time symbol stubs, never shipped with apps.
func (t *Tools) LinuxLinkInputs(shared, staticCXX bool) []string {
	flags := []string{"-nostdlib", "-Wl,--as-needed", "-Wl,--allow-shlib-undefined", "-Wl,--build-id=none"}
	add := func(names ...string) {
		for _, name := range names {
			flags = append(flags, filepath.Join(t.Root, "sysroot", "lib", name))
		}
	}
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
