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

	"kaede/internal/timings"
	"golang.org/x/sys/unix"
)

// 内部启动协议使用自执行入口和独立的状态管道。
// ExtraFiles 中第一个文件在子进程中的描述符为 3。
const (
	offlineToolArgument = "--cpx-internal-offline-tool"
	offlineToolSelf     = "/proc/self/exe"
	offlineToolStatusFD = 3
	offlineToolErrorMax = 1024
)

// RunToolCommand 为工具及其后代启用网络隔离，
// 编译所需的文件和本地管道仍可用于输入、输出和诊断。
func RunToolCommand(ctx context.Context, cmd *exec.Cmd) error {
	return runLinuxToolCommand(ctx, cmd, nil)
}

// runLinuxToolCommand 重新执行当前程序，在子进程中安装限制后才替换为目标工具。
// 传入生成器目录时额外启用文件系统和进程限制。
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
	// 标准流也可能绑定套接字。启动前检查显式传入的文件描述符，禁止通过标准流继承已有网络连接。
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
	// 启动错误通过单独的有界管道返回，避免与编译器自身的标准错误和退出状态混淆。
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

// init 只处理内部工具启动参数。核实状态管道后将当前协程固定到系统线程，
// 在同一线程应用隔离规则并执行目标程序。
func init() {
	if len(os.Args) < 4 || os.Args[1] != offlineToolArgument && os.Args[1] != offlineGeneratorArgument {
		return
	}
	var status unix.Stat_t
	if err := unix.Fstat(offlineToolStatusFD, &status); err != nil || status.Mode&unix.S_IFMT != unix.S_IFIFO {
		fmt.Fprintln(os.Stderr, "OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: missing internal tool startup pipe")
		os.Exit(125)
	}
	// 编译器继承 seccomp 过滤规则，但不能继承内部启动管道。exec 成功后写端自动关闭。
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

// offlineToolStartupFailed 把阶段标识和截断后的错误写入启动管道，以固定状态退出。
// 调用方据首字节区分隔离配置失败和工具启动失败。
func offlineToolStartupFailed(kind byte, err error) {
	status := append([]byte{kind}, err.Error()...)
	_, _ = unix.Write(offlineToolStatusFD, status[:min(len(status), offlineToolErrorMax)])
	os.Exit(125)
}

// installOfflineToolFilter 安装适用于普通工具的离线规则，
// 不附加生成器特有的进程和文件元数据限制。
func installOfflineToolFilter() error {
	return installLinuxToolFilter(false)
}

// installLinuxToolFilter 按当前架构构造 seccomp 过滤程序，先核对系统调用架构，
// 再拒绝网络相关调用。生成器还要限制子进程、跨进程访问和文件元数据操作。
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
		// x32 与 x86-64 共用审计架构标识，但调用号带第 30 位标记。
		// 5.4 以前的内核也接受未带标记的 512 至 547 号调用。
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
		// io_uring 能在没有直接调用 socket 的情况下操作套接字，
		// pidfd_getfd 能复制其他进程的文件描述符，因此一并限制。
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
		// clone3 的标志位通过指针传入，seccomp 无法直接判断。
		// 返回 ENOSYS 让 libc 改用可检查标志位的 clone 创建线程。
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
	// 要求线程组同步安装过滤规则。即使 errno 为零，非零线程号也表示某个线程未能同步，
	// 不能继续启动。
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
