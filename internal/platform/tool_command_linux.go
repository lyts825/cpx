//go:build linux && (amd64 || arm64)

package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"unsafe"

	"cpx/internal/timings"
	"golang.org/x/sys/unix"
)

const (
	offlineToolArgument = "--cpx-internal-offline-tool"
	offlineToolSelf     = "/proc/self/exe"
	offlineToolStatusFD = 3
	offlineToolErrorMax = 1024
)

// RunToolCommand applies network isolation to the tool and its descendants.
// Compiler input, output and errors may still use files and local pipes.
func RunToolCommand(ctx context.Context, cmd *exec.Cmd) error {
	return runLinuxToolCommand(ctx, cmd, nil)
}

func runLinuxToolCommand(ctx context.Context, cmd *exec.Cmd, generatorPaths []string) error {
	staged := timings.Start(ctx, timings.Sandbox)
	if err := ctx.Err(); err != nil {
		return err
	}
	if cmd.Err != nil {
		return cmd.Err
	}
	if !filepath.IsAbs(cmd.Path) || len(cmd.ExtraFiles) != 0 {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: tool requires an absolute path and cannot inherit extra descriptors")
	}
	for _, stream := range []any{cmd.Stdin, cmd.Stdout, cmd.Stderr} {
		if f, ok := stream.(*os.File); ok {
			info, err := f.Stat()
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSocket != 0 {
				return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: a tool cannot inherit a network socket")
			}
		}
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: open tool startup pipe: %w", err)
	}
	defer reader.Close()
	tool := cmd.Path
	argv := cmd.Args
	if len(argv) == 0 {
		argv = []string{tool}
	}
	cmd.Path = offlineToolSelf
	if len(generatorPaths) == 0 {
		cmd.Args = append([]string{offlineToolSelf, offlineToolArgument, tool}, argv...)
	} else {
		cmd.Args = append([]string{offlineToolSelf, offlineGeneratorArgument}, generatorPaths...)
		cmd.Args = append(append(cmd.Args, tool), argv...)
	}
	cmd.ExtraFiles = []*os.File{writer}
	staged()
	commandErr := RunCommand(ctx, cmd)
	_ = writer.Close()
	status, readErr := io.ReadAll(io.LimitReader(reader, offlineToolErrorMax))
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), commandErr)
	}
	if readErr != nil {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: read tool startup status: %w", readErr)
	}
	if len(status) != 0 {
		if status[0] == 's' {
			return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: %s", status[1:])
		}
		return fmt.Errorf("start isolated tool %s: %s", tool, status[1:])
	}
	var pathErr *os.PathError
	if errors.As(commandErr, &pathErr) && pathErr.Path == offlineToolSelf {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: launch isolated tool process: %w", commandErr)
	}
	return commandErr
}

func init() {
	if len(os.Args) < 4 || os.Args[1] != offlineToolArgument && os.Args[1] != offlineGeneratorArgument {
		return
	}
	var status unix.Stat_t
	if err := unix.Fstat(offlineToolStatusFD, &status); err != nil || status.Mode&unix.S_IFMT != unix.S_IFIFO {
		fmt.Fprintln(os.Stderr, "OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: missing internal tool startup pipe")
		os.Exit(125)
	}
	// The compiler inherits the seccomp program, but never the startup pipe.
	unix.CloseOnExec(offlineToolStatusFD)
	runtime.LockOSThread()
	args := os.Args[2:]
	generator := os.Args[1] == offlineGeneratorArgument
	if generator {
		if len(args) < 5 {
			offlineToolStartupFailed('s', errors.New("invalid native generator sandbox arguments"))
		}
		if err := confineLinuxGenerator(args[3], args[0], args[1], args[2]); err != nil {
			offlineToolStartupFailed('s', err)
		}
		args = args[3:]
	}
	if err := installLinuxToolFilter(generator); err != nil {
		offlineToolStartupFailed('s', err)
	}
	if err := unix.Exec(args[0], args[1:], os.Environ()); err != nil {
		offlineToolStartupFailed('x', err)
	}
}

func offlineToolStartupFailed(kind byte, err error) {
	status := append([]byte{kind}, err.Error()...)
	_, _ = unix.Write(offlineToolStatusFD, status[:min(len(status), offlineToolErrorMax)])
	os.Exit(125)
}

func installOfflineToolFilter() error {
	return installLinuxToolFilter(false)
}

func installLinuxToolFilter(generator bool) error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	arch := uint32(unix.AUDIT_ARCH_AARCH64)
	if runtime.GOARCH == "amd64" {
		arch = unix.AUDIT_ARCH_X86_64
	}
	const load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	const equal = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const ret = unix.BPF_RET | unix.BPF_K
	deny := unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)}
	filter := []unix.SockFilter{
		{Code: load, K: 4}, // seccomp_data.arch
		{Code: equal, K: arch, Jt: 1},
		{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: load, K: 0}, // seccomp_data.nr
	}
	if runtime.GOARCH == "amd64" {
		// x32 uses the same audit architecture with bit 30 set in the syscall.
		// Kernels before 5.4 also accepted bare x32 syscall numbers 512–547.
		const atLeast = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
		filter = append(filter,
			unix.SockFilter{Code: atLeast, K: 1 << 30, Jf: 1}, deny,
			unix.SockFilter{Code: atLeast, K: 512, Jf: 2},
			unix.SockFilter{Code: atLeast, K: 548, Jt: 1}, deny,
		)
	}
	blocked := []uint32{
		unix.SYS_SOCKET, unix.SYS_SOCKETPAIR, unix.SYS_CONNECT, unix.SYS_ACCEPT, unix.SYS_ACCEPT4,
		unix.SYS_BIND, unix.SYS_LISTEN, unix.SYS_SENDTO, unix.SYS_RECVFROM, unix.SYS_SENDMSG, unix.SYS_RECVMSG,
		unix.SYS_SENDMMSG, unix.SYS_RECVMMSG, unix.SYS_SHUTDOWN, unix.SYS_GETSOCKNAME, unix.SYS_GETPEERNAME,
		unix.SYS_GETSOCKOPT, unix.SYS_SETSOCKOPT,
		// io_uring can create and operate on sockets without a socket syscall.
		// pidfd_getfd can duplicate a descriptor from another process.
		unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER, unix.SYS_PIDFD_GETFD,
	}
	if generator {
		blocked = append(blocked, unix.SYS_SETSID, unix.SYS_SETPGID, unix.SYS_UNSHARE, unix.SYS_SETNS,
			unix.SYS_PTRACE, unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV,
			unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_KILL, unix.SYS_TKILL, unix.SYS_PIDFD_SEND_SIGNAL,
			unix.SYS_RT_SIGQUEUEINFO, unix.SYS_RT_TGSIGQUEUEINFO)
		blocked = append(blocked, linuxGeneratorMetadataSyscalls()...)
		if runtime.GOARCH == "amd64" {
			const nativeFork, nativeVfork = 57, 58
			blocked = append(blocked, nativeFork, nativeVfork)
		}
		// clone3 accepts a pointer whose flags seccomp cannot inspect. ENOSYS
		// permits libc to use clone for threads with readable flag bits.
		const argsLow = 16
		const bitsSet = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
		filter = append(filter,
			unix.SockFilter{Code: equal, K: unix.SYS_CLONE3, Jf: 1},
			unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
			unix.SockFilter{Code: equal, K: unix.SYS_CLONE, Jf: 4},
			unix.SockFilter{Code: load, K: argsLow},
			unix.SockFilter{Code: bitsSet, K: unix.CLONE_THREAD, Jt: 1},
			deny,
			unix.SockFilter{Code: load, K: 0},
			unix.SockFilter{Code: equal, K: unix.SYS_TGKILL, Jf: 4},
			unix.SockFilter{Code: load, K: argsLow},
			unix.SockFilter{Code: equal, K: uint32(unix.Getpid()), Jt: 1},
			deny,
			unix.SockFilter{Code: load, K: 0},
		)
	}
	for _, nr := range blocked {
		filter = append(filter, unix.SockFilter{Code: equal, K: nr, Jf: 1}, deny)
	}
	filter = append(filter, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	thread, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program)))
	runtime.KeepAlive(filter)
	if errno != 0 {
		return fmt.Errorf("install seccomp network filter: %w", errno)
	}
	if thread != 0 {
		return fmt.Errorf("could not synchronize seccomp network filter with thread %d", thread)
	}
	return nil
}
