//go:build linux && (amd64 || arm64)

package platform

import (
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

const offlineGeneratorArgument = "--cpx-internal-offline-generator"

func runConfinedGenerator(ctx context.Context, cmd *exec.Cmd, tools, input, output string) error {
	return runLinuxToolCommand(ctx, cmd, []string{tools, input, output})
}

func generatorRuntimeEnvironment(tools string) []string { return []string{"LD_LIBRARY_PATH=" + tools} }

// Landlock does not mediate permission, ownership, timestamp, or extended
// attribute operations. A generator only needs to read and write file data.
func linuxGeneratorMetadataSyscalls() []uint32 {
	calls := []uint32{
		unix.SYS_FCHMOD, unix.SYS_FCHMODAT, unix.SYS_FCHMODAT2,
		unix.SYS_FCHOWN, unix.SYS_FCHOWNAT, unix.SYS_UTIMENSAT,
		unix.SYS_SETXATTR, unix.SYS_LSETXATTR, unix.SYS_FSETXATTR, unix.SYS_SETXATTRAT,
		unix.SYS_GETXATTR, unix.SYS_LGETXATTR, unix.SYS_FGETXATTR, unix.SYS_GETXATTRAT,
		unix.SYS_LISTXATTR, unix.SYS_LLISTXATTR, unix.SYS_FLISTXATTR, unix.SYS_LISTXATTRAT,
		unix.SYS_REMOVEXATTR, unix.SYS_LREMOVEXATTR, unix.SYS_FREMOVEXATTR, unix.SYS_REMOVEXATTRAT,
	}
	if runtime.GOARCH == "amd64" {
		// Legacy x86-64 entry points are absent from the arm64 syscall table.
		const chmod, chown, lchown, utime, utimes, futimesat = 90, 92, 94, 132, 235, 261
		calls = append(calls, chmod, chown, lchown, utime, utimes, futimesat)
	}
	return calls
}

func confineLinuxGenerator(program, tools, input, output string) error {
	const queryABI = 1
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, queryABI)
	if errno != 0 {
		return fmt.Errorf("native generator needs Linux Landlock ABI 3 or newer: %w", errno)
	}
	if abi < 3 {
		return fmt.Errorf("native generator needs Linux Landlock ABI 3 or newer (found %d)", abi)
	}
	const read = unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
	const execute = unix.LANDLOCK_ACCESS_FS_EXECUTE
	const write = unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE
	const unavailable = unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_SYM | unix.LANDLOCK_ACCESS_FS_REFER
	var ruleset = unix.LandlockRulesetAttr{Access_fs: read | write | execute | unavailable}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&ruleset)), unsafe.Sizeof(ruleset.Access_fs), 0)
	if errno != 0 {
		return fmt.Errorf("create native generator Landlock rules: %w", errno)
	}
	defer unix.Close(int(fd))
	for _, rule := range []struct {
		path   string
		access uint64
	}{{program, execute | unix.LANDLOCK_ACCESS_FS_READ_FILE}, {tools, read}, {input, read}, {output, read | write}} {
		if err := addLinuxGeneratorRule(fd, rule.path, rule.access); err != nil {
			return err
		}
	}
	loader, err := linuxGeneratorLoader(program)
	if err != nil {
		return err
	}
	if loader != "" {
		for _, path := range linuxLoaderDirectories {
			if err := addLinuxGeneratorRule(fd, path, read); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := addLinuxGeneratorRule(fd, "/etc/ld.so.cache", unix.LANDLOCK_ACCESS_FS_READ_FILE); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := addLinuxGeneratorRule(fd, loader, execute|unix.LANDLOCK_ACCESS_FS_READ_FILE); err != nil {
			return err
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set native generator no_new_privs: %w", err)
	}
	credentials := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var noCapabilities [2]unix.CapUserData
	if err := unix.Capset(&credentials, &noCapabilities[0]); err != nil {
		return fmt.Errorf("drop native generator capabilities: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); errno != 0 {
		return fmt.Errorf("apply native generator Landlock rules: %w", errno)
	}
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: maxGeneratorOutputs, Max: maxGeneratorOutputs}); err != nil {
		return fmt.Errorf("limit native generator output size: %w", err)
	}
	return nil
}

func addLinuxGeneratorRule(fd uintptr, path string, access uint64) error {
	parent, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open native generator sandbox path %q: %w", path, err)
	}
	defer unix.Close(parent)
	attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(parent)}
	if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, unix.LANDLOCK_RULE_PATH_BENEATH,
		uintptr(unsafe.Pointer(&attr)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("add native generator sandbox path %q: %w", path, errno)
	}
	return nil
}

var linuxLoaderDirectories = []string{"/usr/lib", "/usr/lib64", "/lib", "/lib64"}

func linuxGeneratorLoader(program string) (string, error) {
	binary, err := elf.Open(program)
	if err != nil {
		return "", fmt.Errorf("native generator is not a supported ELF executable: %w", err)
	}
	defer binary.Close()
	for _, header := range binary.Progs {
		if header.Type != elf.PT_INTERP {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(header.Open(), 4097))
		if err != nil || len(data) < 2 || len(data) > 4096 || data[len(data)-1] != 0 {
			return "", fmt.Errorf("native generator has an invalid ELF interpreter")
		}
		loader := string(data[:len(data)-1])
		if !filepath.IsAbs(loader) || strings.ContainsRune(loader, 0) {
			return "", fmt.Errorf("native generator needs a system ELF interpreter")
		}
		canonical, err := filepath.EvalSymlinks(loader)
		if err != nil {
			return "", err
		}
		for _, dir := range linuxLoaderDirectories {
			relative, err := filepath.Rel(dir, canonical)
			if err == nil && relative != "." && filepath.IsLocal(relative) {
				return canonical, nil
			}
		}
		return "", fmt.Errorf("native generator needs an ELF interpreter in the host system library directories")
	}
	return "", nil
}
