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

// offlineGeneratorArgument 区分原生生成器启动和普通工具启动，前者还要传入三个受限目录。
const offlineGeneratorArgument = "--cpx-internal-offline-generator"

// runConfinedGenerator 按工具、输入、输出的固定顺序传递目录，
// 供重新启动的内部进程安装文件系统规则。
func runConfinedGenerator(ctx context.Context, cmd *exec.Cmd, tools, input, output string) error {
	return runLinuxToolCommand(ctx, cmd, []string{tools, input, output})
}

// generatorRuntimeEnvironment 将暂存的运行库目录加入动态加载器搜索路径，
// 不继承宿主已有的 LD_LIBRARY_PATH。
func generatorRuntimeEnvironment(tools string) []string { return []string{"LD_LIBRARY_PATH=" + tools} }

// linuxGeneratorMetadataSyscalls 列出需要在 Landlock 之外单独过滤的系统调用，
// 涵盖权限、所有者、时间戳和扩展属性等生成器无需更改的元数据。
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
		// 这些旧版 x86-64 系统调用在 arm64 的调用表中不存在。
		const chmod, chown, lchown, utime, utimes, futimesat = 90, 92, 94, 132, 235, 261
		calls = append(calls, chmod, chown, lchown, utime, utimes, futimesat)
	}
	return calls
}

// confineLinuxGenerator 在执行生成器前设置 Landlock 访问范围、清除进程能力并限制单个输出文件大小。
// 任一步不受支持或失败都应终止启动。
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
	// 将禁止的操作也纳入规则集的管控范围，随后只为各路径授予确实需要的权限。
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
	// 只有动态链接的 ELF 才需要读取宿主系统库和加载器缓存，
	// 额外的执行权限仅授予已验证的解释器路径。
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
	// 内核限制单个文件长度，所有输出合计的上限还要在收集结果时验证。
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: maxGeneratorOutputs, Max: maxGeneratorOutputs}); err != nil {
		return fmt.Errorf("limit native generator output size: %w", err)
	}
	return nil
}

// addLinuxGeneratorRule 通过 O_PATH 句柄把访问权限关联到实际文件或目录，
// 规则添加完即可关闭临时句柄。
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

// linuxLoaderDirectories 限定动态加载器的来源范围，
// 并用于配置动态链接程序可读取的系统库目录。
var linuxLoaderDirectories = []string{"/usr/lib", "/usr/lib64", "/lib", "/lib64"}

// linuxGeneratorLoader 从 ELF 的 PT_INTERP 段读取有长度上限的解释器路径。
// 解析链接后仍须位于允许的系统库目录内，无解释器段时返回空串。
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
