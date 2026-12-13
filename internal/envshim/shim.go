package envshim

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"cpx/internal/platform"
)

const LeaseFile = ".cpx-env.lock"

// Acquire a shared lease before opening metadata so a reader cannot observe
// an index and files from different publications.
func ReadLease(root string) (func() error, error) {
	if _, err := os.Lstat(filepath.Join(root, LeaseFile)); os.IsNotExist(err) {
		if _, err := os.Stat(filepath.Join(root, MetadataFile)); err != nil {
			return nil, fmt.Errorf("ENV_NOT_FOUND: %s", root)
		}
	}
	// Admission closes the gap between unlinking the lease file and
	// removing an environment on Windows. Other readers hold this directory
	// mutex only until they have acquired their shared file lease.
	var admit func() error
	for attempt := 0; attempt < 20; attempt++ {
		unlock, ok, err := platform.TryDirectoryLease(root)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("ENV_NOT_FOUND: %s", root)
			}
			return nil, err
		}
		if ok {
			admit = unlock
			break
		}
		time.Sleep(time.Millisecond)
	}
	if admit == nil {
		return nil, fmt.Errorf("ENV_BUSY: %s", root)
	}
	defer admit()
	release, ok, err := platform.TryLeaseFile(filepath.Join(root, LeaseFile), platform.SharedLease)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("ENV_BUSY: %s", root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		_ = release()
		return nil, err
	}
	for _, entry := range entries {
		if suffix, found := strings.CutPrefix(entry.Name(), ".backup-"); found && entry.IsDir() && suffix != "" && strings.Trim(suffix, "0123456789") == "" {
			if _, err := os.Lstat(filepath.Join(root, entry.Name(), "journal.json")); !os.IsNotExist(err) {
				_ = release()
				return nil, fmt.Errorf("ENV_BUSY: 未完成的环境事务，请先运行 cpx env repair --verify")
			}
		}
	}
	return release, nil
}

var Roles = []string{"cc", "c++", "clang", "clang++", "ar", "ranlib", "ld.lld", "pkg-config", "cpx-cc", "cpx-c++"}

var MSVCRoles = []string{"rc", "mt"}

var HostVariables = []string{"CPATH", "C_INCLUDE_PATH", "CPLUS_INCLUDE_PATH", "LIBRARY_PATH", "CCC_OVERRIDE_OPTIONS", "INCLUDE", "LIB"}

func roleOf(arg string) string {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(arg)), ".exe")
}

func IsShimInvocation(arg string) bool {
	role := roleOf(arg)
	return role == "cpx-shim" || slices.Contains(Roles, role) || runtime.GOOS == "windows" && slices.Contains(MSVCRoles, role)
}

func Main(argv []string) int {
	role := roleOf(argv[0])
	if override := os.Getenv("CPX_SHIM_TOOL"); override != "" {
		role = roleOf(override)
	}
	root := os.Getenv("CPX_SHIM_ENV")
	if root == "" {
		exe, err := os.Executable()
		if err != nil {
			return failure(os.Stderr, "ENV_NOT_FOUND", err)
		}
		root = filepath.Dir(filepath.Dir(exe))
	}
	release, err := ReadLease(root)
	if err != nil {
		code, _, _ := strings.Cut(err.Error(), ": ")
		return failure(os.Stderr, code, err)
	}
	defer release()
	m, err := LoadMetadata(root)
	if err != nil {
		code, _, _ := strings.Cut(err.Error(), ": ")
		return failure(os.Stderr, code, err)
	}
	if err := RequireCurrent(root, m); err != nil {
		code, _, _ := strings.Cut(err.Error(), ": ")
		return failure(os.Stderr, code, err)
	}
	_, releaseCache, err := platform.LeaseCacheContext(context.Background(), m.CacheDir(), platform.SharedLease)
	if err != nil {
		return failure(os.Stderr, "ENV_BUSY", err)
	}
	defer releaseCache()
	if role == "pkg-config" {
		return PkgConfig(root, m.Isolation, argv[1:], os.Stdout, os.Stderr)
	}
	tool := m.Toolchain.CC
	switch role {
	case "cc", "clang", "cpx-cc":
	case "c++", "clang++", "cpx-c++":
		tool = m.Toolchain.CXX
	case "ar", "ranlib":
		tool = m.Toolchain.AR
	case "ld.lld":
		tool = m.Toolchain.Linker
	case "rc", "mt":
		if m.Toolchain.Flavor != "msvc" {
			return failure(os.Stderr, "TARGET_UNSUPPORTED", fmt.Errorf("%s requires an MSVC environment", role))
		}
		tool = Tool{Path: "bin/" + role + ".exe"}
		if role == "rc" {
			for _, sub := range []string{"vc/include", "sdk/include/ucrt", "sdk/include/shared", "sdk/include/um"} {
				tool.Args = append(tool.Args, "/I", filepath.Join(m.ToolRoot(), filepath.FromSlash(sub)))
			}
		}
	default:
		fmt.Fprintf(os.Stderr, "error[USAGE]: 未知工具 %q\n", role)
		return 2
	}
	if m.Toolchain.Flavor == "msvc" && (tool.Path == m.Toolchain.CC.Path || tool.Path == m.Toolchain.CXX.Path) {
		if err := validateMSVCFlags(m.CRT, argv[1:]); err != nil {
			return failure(os.Stderr, "RUNTIME_ABI_CONFLICT", err)
		}
	}
	toolRoot := m.ToolRoot()
	file := filepath.Join(toolRoot, filepath.FromSlash(tool.Path))
	if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return failure(os.Stderr, "ENV_TOOLCHAIN_MISSING", fmt.Errorf("%s", file))
	}
	args := make([]string, 0, len(tool.Args)+len(argv))
	for _, arg := range tool.Args {
		args = append(args, strings.ReplaceAll(arg, "${TOOLCHAIN_ROOT}", toolRoot))
	}
	// External CMake and cpx-c++ must link the same importable shared
	// memory that the project builder and VM expect.
	if platform.IsWASI(m.Target) && (tool.Path == m.Toolchain.CC.Path || tool.Path == m.Toolchain.CXX.Path) && driverLinks(argv[1:]) {
		args = append(args, platform.WASILinkArgs(m.Target)...)
	}
	if role == "ranlib" {
		if len(argv) == 1 {
			return 0
		}
		if m.Toolchain.Flavor == "zig" {
			args = []string{"ranlib"}
		} else if argv[1] != "--version" {
			args = append(args, "s")
		}
	}
	if role == "cpx-cc" || role == "cpx-c++" {
		installation, err := LoadInstallation(root, m)
		if err != nil {
			return failure(os.Stderr, "ENV_CORRUPT", err)
		}
		compile, link, err := DependencyFlags(root, m, installation, role == "cpx-c++", argv[1:])
		if err != nil {
			return failure(os.Stderr, "ENV_CORRUPT", err)
		}
		args = append(args, compile...)
		args = append(args, argv[1:]...)
		args = append(args, link...)
	} else {
		args = append(args, argv[1:]...)
	}
	var remove []string
	if m.Isolation == "strict" {
		remove = HostVariables
	}
	env := os.Environ()
	values := map[string]string{"PATH": Prepend(filepath.Dir(file), Value(env, "PATH"))}
	if m.Toolchain.Flavor == "msvc" {
		var dirs []string
		for _, d := range []string{"vc/lib", "sdk/lib/ucrt", "sdk/lib/um"} {
			dirs = append(dirs, filepath.Join(toolRoot, filepath.FromSlash(d)))
		}
		values["LIB"] = strings.Join(dirs, string(os.PathListSeparator))
	}
	if m.Toolchain.Flavor == "zig" {
		zig := filepath.Join(m.CacheDir(), "zig", m.Toolchain.Digest)
		values["ZIG_GLOBAL_CACHE_DIR"], values["ZIG_LOCAL_CACHE_DIR"] = filepath.Join(zig, "global"), filepath.Join(zig, "local")
	}
	if m.Generation != "" {
		// Keep the lease holder alive even where exec closes lock descriptors.
		return child(file, args, UpdateEnvironment(env, values, remove))
	}
	return invoke(file, args, UpdateEnvironment(env, values, remove))
}

// Clang's GNU driver uses -MD and -MT for dependency files. Only
// inspect explicit runtime and target selections, never those switches.
func validateMSVCFlags(crt string, args []string) error {
	expected := map[string]string{"MT": "static", "MD": "dll", "MDd": "dll_dbg"}[crt]
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if value, found := strings.CutPrefix(arg, "-fms-runtime-lib="); found && value != expected {
			return fmt.Errorf("CRT %s 需要 -fms-runtime-lib=%s，收到 %s", crt, expected, arg)
		}
		target, selected := strings.CutPrefix(arg, "--target=")
		if (arg == "-target" || arg == "--target") && i+1 < len(args) {
			target, selected = args[i+1], true
		}
		if selected && target != platform.MSVCTarget {
			return fmt.Errorf("当前 MSVC 环境目标为 %s，收到 %s", platform.MSVCTarget, target)
		}
	}
	return nil
}

func failure(w io.Writer, code string, err error) int {
	detail := strings.TrimPrefix(err.Error(), code+": ")
	fmt.Fprintf(w, "error[%s]: %s\n", code, detail)
	switch code {
	case "ARTIFACT_UNTRUSTED":
		return 4
	case "CONFIG_INVALID":
		return 2
	case "ENV_BUSY":
		fmt.Fprintln(w, "  hint: 等待正在运行的环境操作结束后重试")
		return 5
	case "TARGET_UNSUPPORTED", "RUNTIME_ABI_CONFLICT":
		fmt.Fprintln(w, "  hint: 使用与当前环境匹配的目标和运行库，或选择相应环境")
		return 2
	}
	fmt.Fprintln(w, "  hint: 运行 `cpx env repair --verify` 修复环境")
	if code == "ENV_STALE" {
		return 2
	}
	if code == "ENV_CORRUPT" {
		return 4
	}
	return 3
}

func sameKey(a, b string) bool { return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b) }

func Value(env []string, name string) string {
	for _, item := range env {
		key, value, _ := strings.Cut(item, "=")
		if sameKey(key, name) {
			return value
		}
	}
	return ""
}

func Prepend(first, rest string) string {
	if rest == "" {
		return first
	}
	return first + string(os.PathListSeparator) + rest
}

func UpdateEnvironment(env []string, values map[string]string, remove []string) []string {
	next := make([]string, 0, len(env)+len(values))
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		drop := slices.ContainsFunc(remove, func(name string) bool { return sameKey(key, name) })
		for name := range values {
			drop = drop || sameKey(key, name)
		}
		if !drop {
			next = append(next, item)
		}
	}
	for key, value := range values {
		next = append(next, key+"="+value)
	}
	return next
}

func child(file string, args, env []string) int {
	cmd := exec.Command(file, args...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() >= 0 {
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err)
		return 5
	}
	return 0
}
