package toolchain

import (
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"
)

const (
	linuxInterpreter = "/lib64/ld-linux-x86-64.so.2"
	glibcABI         = "GLIBC_2.17"
)

func checkHost(*index) error {
	var host unix.Utsname
	if err := unix.Uname(&host); err != nil {
		return fmt.Errorf("read host Linux kernel version: %w", err)
	}
	return checkLinuxBaseline(unix.ByteSliceToString(host.Release[:]), checkSystemGlibc)
}

func checkLinuxBaseline(release string, checkGlibc func() error) error {
	var major, minor uint64
	if _, err := fmt.Sscanf(release, "%d.%d", &major, &minor); err != nil {
		return fmt.Errorf("invalid host Linux kernel version %q", release)
	}
	if major < 3 || major == 3 && minor < 2 {
		return fmt.Errorf("this toolchain requires Linux kernel 3.2 or newer. Host kernel is %s", release)
	}
	return checkGlibc()
}

func checkSystemGlibc() error {
	loaderPath, err := filepath.EvalSymlinks(linuxInterpreter)
	if err != nil {
		return fmt.Errorf("this toolchain requires the x86-64 glibc interpreter %s: %w", linuxInterpreter, err)
	}
	loader, err := openSystemELF(loaderPath, filepath.Base(linuxInterpreter))
	if err != nil {
		return err
	}
	defer loader.Close()

	// Most glibc installations put ld-linux and libc together. Use only
	// conventional system directories if the loader is installed separately.
	dirs := []string{
		filepath.Dir(loaderPath), "/lib/x86_64-linux-gnu", "/lib64", "/usr/lib64",
		"/usr/lib/x86_64-linux-gnu", "/lib", "/usr/lib",
	}
	for _, dir := range dirs {
		name := filepath.Join(dir, "libc.so.6")
		libc, err := openSystemELF(name, "libc.so.6")
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		defer libc.Close()
		versions, err := libc.DynamicVersions()
		if err != nil {
			return fmt.Errorf("read glibc ABI versions from %s: %w", name, err)
		}
		if !hasGlibcBaseline(versions) {
			return fmt.Errorf("this toolchain requires glibc 2.17 or newer with the %s ABI. %s does not provide it", glibcABI, name)
		}
		return nil
	}
	return errors.New("this toolchain requires glibc 2.17 or newer. libc.so.6 was not found in the system library directories")
}

func openSystemELF(filename, soname string) (*elf.File, error) {
	info, err := os.Stat(filename)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected a regular system library at %s", filename)
	}
	file, err := elf.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("read system library %s: %w", filename, err)
	}
	names, err := file.DynString(elf.DT_SONAME)
	if err != nil || len(names) != 1 || names[0] != soname || file.Machine != elf.EM_X86_64 ||
		file.Class != elf.ELFCLASS64 || file.Data != elf.ELFDATA2LSB || file.Type != elf.ET_DYN {
		file.Close()
		return nil, fmt.Errorf("%s is not the expected x86-64 system library %s", filename, soname)
	}
	return file, nil
}

func hasGlibcBaseline(versions []elf.DynamicVersion) bool {
	return slices.ContainsFunc(versions, func(version elf.DynamicVersion) bool {
		return version.Name == glibcABI
	})
}
