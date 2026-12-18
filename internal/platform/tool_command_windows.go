package platform

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// securityCapabilitiesAttribute 是扩展启动属性中指定 AppContainer 身份与能力集合的属性编号。
const securityCapabilitiesAttribute = 0x00020009

// toolSecurityCapabilities 对应 Windows 的 SECURITY_CAPABILITIES 布局。只设置会话 SID，
// 保持能力数组为空。
type toolSecurityCapabilities struct {
	sid          *windows.SID
	capabilities *windows.SIDAndAttributes
	count        uint32
	reserved     uint32
}

// RunToolCommand 无法从任意命令安全推断需要暂存的输入，
// Windows 构建须先准备文件再使用 WindowsToolSandbox.Run。应用和测试仍使用 RunCommand。
func RunToolCommand(ctx context.Context, _ *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return toolSandboxUnavailable("start Windows tool", errors.New("native tools require a staged AppContainer session"))
}

// Run 在当前会话的 AppContainer 中运行工具。子进程首次恢复执行前就加入作业对象，
// 使其后代也受同一作业管理。
func (s *WindowsToolSandbox) Run(ctx context.Context, cmd *exec.Cmd) error {
	return s.run(ctx, cmd, false)
}

// runGenerator 在普通工具隔离基础上启用生成器限制，包括单进程配额和工作目录内的用户环境。
func (s *WindowsToolSandbox) runGenerator(ctx context.Context, cmd *exec.Cmd) error {
	return s.run(ctx, cmd, true)
}

// run 在会话读锁下验证程序与工作目录都位于映射盘内。命令或会话任一方取消都会中止运行，
// 子进程不接受外部标准输入。
func (s *WindowsToolSandbox) run(ctx context.Context, cmd *exec.Cmd, generator bool) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	running, cancel := context.WithCancel(ctx)
	stopSession := context.AfterFunc(s.ctx, cancel)
	defer func() { stopSession(); cancel() }()
	dir := cmd.Dir
	if dir == "" {
		dir = s.Drive
	}
	for _, value := range []string{cmd.Path, dir} {
		rel, err := filepath.Rel(s.Drive, value)
		if err != nil || !filepath.IsAbs(value) || !filepath.IsLocal(rel) {
			return toolSandboxUnavailable("validate staged Windows tool path", fmt.Errorf("%q is outside %s", value, s.Drive))
		}
	}
	if cmd.Stdin != nil {
		return toolSandboxUnavailable("prepare Windows tool standard streams", errors.New("Windows native tools require empty standard input"))
	}
	if generator {
		for _, name := range []string{"LOCALAPPDATA", "APPDATA", "USERPROFILE"} {
			cmd.Env = append(cmd.Env, name+"="+dir)
		}
	}
	return s.runToolProcess(running, cmd, dir, generator)
}

// runToolProcess 创建受作业对象管理的挂起进程，显式限定可继承句柄并验证容器令牌。
// 完成后收集退出状态、管道和清理错误。
func (s *WindowsToolSandbox) runToolProcess(ctx context.Context, cmd *exec.Cmd, dir string, generator bool) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return toolSandboxUnavailable("create Windows tool job", err)
	}
	defer windows.CloseHandle(job)
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	// 生成器只能使用一个活动进程，普通编译工具仍可在同一作业内启动其他工具。
	if generator {
		limits.BasicLimitInformation.LimitFlags |= windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS
		limits.BasicLimitInformation.ActiveProcessLimit = 1
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return toolSandboxUnavailable("configure Windows tool job", err)
	}
	attributes, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return toolSandboxUnavailable("create Windows tool process attributes", err)
	}
	defer attributes.Delete()
	capabilities := toolSecurityCapabilities{sid: s.app}
	if err := attributes.Update(securityCapabilitiesAttribute, unsafe.Pointer(&capabilities), unsafe.Sizeof(capabilities)); err != nil {
		return toolSandboxUnavailable("set empty AppContainer capabilities", err)
	}
	streams, err := newToolStreams(cmd.Stdout, cmd.Stderr)
	if err != nil {
		return toolSandboxUnavailable("prepare Windows tool standard streams", err)
	}
	defer streams.close()
	if err := attributes.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&streams.handles[0]),
		uintptr(len(streams.handles))*unsafe.Sizeof(windows.Handle(0))); err != nil {
		return toolSandboxUnavailable("set Windows tool handle whitelist", err)
	}
	startup := windows.StartupInfoEx{ProcThreadAttributeList: attributes.List()}
	startup.StartupInfo.Cb = uint32(unsafe.Sizeof(startup))
	startup.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
	startup.StartupInfo.StdInput = streams.handles[0]
	startup.StartupInfo.StdOutput = streams.handles[1]
	startup.StartupInfo.StdErr = streams.handles[len(streams.handles)-1]
	path, line, cwd, err := toolStartStrings(cmd, dir)
	if err != nil {
		return toolSandboxUnavailable("encode Windows tool command", err)
	}
	var native windows.ProcessInformation
	env := s.toolEnvironment(cmd.Env)
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_NO_WINDOW | windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT)
	err = windows.CreateProcess(path, line, nil, nil, true, flags, &env[0], cwd, &startup.StartupInfo, &native)
	runtime.KeepAlive(&capabilities)
	streams.closeInherited()
	if err != nil {
		return toolSandboxUnavailable("start suspended Windows AppContainer tool", err)
	}
	defer windows.CloseHandle(native.Process)
	defer windows.CloseHandle(native.Thread)
	// 加入作业或验证令牌失败时不能恢复初始线程。加入前的失败需显式终止，
	// 加入后由作业关闭时统一回收。
	if err := windows.AssignProcessToJobObject(job, native.Process); err != nil {
		_ = windows.TerminateProcess(native.Process, 1)
		return toolSandboxUnavailable("attach suspended tool to Windows job", err)
	}
	if err := checkToolToken(native.Process, s.app); err != nil {
		return toolSandboxUnavailable("verify Windows AppContainer token", err)
	}
	process, err := os.FindProcess(int(native.ProcessId))
	if err != nil {
		return toolSandboxUnavailable("open Windows tool process", err)
	}
	defer process.Release()
	if err := ctx.Err(); err != nil {
		return err
	}
	finishedCancel := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		_ = windows.TerminateJobObject(job, 1)
		close(finishedCancel)
	})
	defer func() {
		if !stopCancel() {
			<-finishedCancel
		}
	}()
	if _, err := windows.ResumeThread(native.Thread); err != nil {
		return toolSandboxUnavailable("resume Windows AppContainer tool", err)
	}
	copied := streams.copyOutput()
	state, waitErr := process.Wait()
	// 等待管道读完之前先结束所有剩余后代，避免它们持有写端使读取迟迟无法结束。
	terminateErr := windows.TerminateJobObject(job, 1)
	copyErr := <-copied
	if waitErr == nil && !state.Success() {
		waitErr = &exec.ExitError{ProcessState: state}
	}
	return errors.Join(ctx.Err(), waitErr, terminateErr, copyErr)
}

// toolStartStrings 将可执行路径、按 Windows 参数规则组合的命令行和工作目录分别编码为 UTF-16，缺少参数时以程序路径作为 argv[0]。
func toolStartStrings(cmd *exec.Cmd, dir string) (path, line, cwd *uint16, err error) {
	path, err = windows.UTF16PtrFromString(cmd.Path)
	if err != nil {
		return nil, nil, nil, err
	}
	args := cmd.Args
	if len(args) == 0 {
		args = []string{cmd.Path}
	}
	line, err = windows.UTF16PtrFromString(windows.ComposeCommandLine(args))
	if err != nil {
		return nil, nil, nil, err
	}
	cwd, err = windows.UTF16PtrFromString(dir)
	return path, line, cwd, err
}

// toolEnvironment 以沙箱临时目录和必要的系统变量为基础，
// 按不区分大小写的名称合并显式环境。排序后编码为以双 NUL 结尾的 UTF-16 环境块。
func (s *WindowsToolSandbox) toolEnvironment(entries []string) []uint16 {
	values := map[string]string{"TEMP": filepath.Join(s.Drive, "work"), "TMP": filepath.Join(s.Drive, "work")}
	// Windows 用这些变量构造 AppContainer 的用户配置环境，后续可由命令提供的变量覆盖。
	for _, name := range []string{"LOCALAPPDATA", "APPDATA", "USERPROFILE", "SYSTEMROOT", "WINDIR"} {
		if value, ok := os.LookupEnv(name); ok {
			values[name] = value
		}
	}
	for _, entry := range entries {
		key, value, found := strings.Cut(entry, "=")
		if found && key != "" && !strings.ContainsRune(entry, 0) {
			values[strings.ToUpper(key)] = value
		}
	}
	names := make([]string, 0, len(values))
	for key := range values {
		names = append(names, key)
	}
	slices.Sort(names)
	var block []uint16
	for _, key := range names {
		block = append(block, utf16.Encode([]rune(key+"="+values[key]))...)
		block = append(block, 0)
	}
	return append(block, 0)
}

// checkToolToken 检查挂起进程的实际令牌，
// 确认它处于预期的 AppContainer 中、没有附加能力且容器 SID 与当前会话匹配。
func checkToolToken(process windows.Handle, expectedSID *windows.SID) error {
	const tokenIsAppContainer, tokenCapabilities, tokenAppContainerSID = 29, 30, 31
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	var sandboxed, size uint32
	if err := windows.GetTokenInformation(token, tokenIsAppContainer, (*byte)(unsafe.Pointer(&sandboxed)), 4, &size); err != nil {
		return err
	}
	if sandboxed != 1 {
		return errors.New("tool process is outside AppContainer")
	}
	data, err := toolTokenInformation(token, tokenCapabilities, 4)
	if err != nil {
		return err
	}
	if count := binary.LittleEndian.Uint32(data); count != 0 {
		return fmt.Errorf("tool AppContainer unexpectedly has %d capabilities", count)
	}
	identity, err := toolTokenInformation(token, tokenAppContainerSID, uint32(unsafe.Sizeof(uintptr(0))))
	if err != nil {
		return err
	}
	sid := *(**windows.SID)(unsafe.Pointer(&identity[0]))
	if sid == nil || !sid.Equals(expectedSID) {
		return errors.New("tool process has an unexpected AppContainer identity")
	}
	return nil
}

// toolTokenInformation 先查询变长令牌数据的长度，再按限定范围分配缓冲区。
// 最小长度由调用方准备读取的字段决定。
func toolTokenInformation(token windows.Token, class, minimum uint32) ([]byte, error) {
	var size uint32
	err := windows.GetTokenInformation(token, class, nil, 0, &size)
	if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) || size < minimum || size > 65536 {
		return nil, fmt.Errorf("unexpected AppContainer token information (%d bytes): %w", size, err)
	}
	data := make([]byte, size)
	if err := windows.GetTokenInformation(token, class, &data[0], size, &size); err != nil {
		return nil, err
	}
	return data, nil
}

// toolStreams 分开管理要传给子进程的句柄、宿主保留的管道读端以及对应的输出目标。
type toolStreams struct {
	handles []windows.Handle
	readers []*os.File
	writers []io.Writer
}

// newToolStreams 创建立即返回 EOF 的标准输入和输出管道。
// 两个输出指向同一个可比较的写入器时共用管道，以保留交错写入的顺序。
func newToolStreams(stdout, stderr io.Writer) (_ *toolStreams, resultErr error) {
	s := new(toolStreams)
	defer func() {
		if resultErr != nil {
			s.close()
		}
	}()
	in, unused, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	_ = unused.Close()
	if err := s.inherit(in); err != nil {
		return nil, err
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	writers := []io.Writer{stdout}
	// 先确认动态类型可以比较，再判断接口值是否相等，
	// 避免比较含切片等不可比较值的接口触发 panic。
	if reflect.TypeOf(stdout) != reflect.TypeOf(stderr) || !reflect.TypeOf(stdout).Comparable() || stdout != stderr {
		writers = append(writers, stderr)
	}
	for _, writer := range writers {
		read, send, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		s.readers = append(s.readers, read)
		s.writers = append(s.writers, writer)
		if err := s.inherit(send); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// inherit 为子进程复制一份可继承句柄并关闭传入的原始文件，
// 复制品只通过启动属性中的明确列表传递。
func (s *toolStreams) inherit(file *os.File) error {
	defer file.Close()
	var child windows.Handle
	host := windows.CurrentProcess()
	if err := windows.DuplicateHandle(host, windows.Handle(file.Fd()), host, &child,
		0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return err
	}
	s.handles = append(s.handles, child)
	return nil
}

// closeInherited 进程创建后立即关闭宿主侧的可继承副本，防止宿主自身持有管道写端。
func (s *toolStreams) closeInherited() {
	for _, handle := range s.handles {
		_ = windows.CloseHandle(handle)
	}
	s.handles = nil
}

// close 清理启动失败或进程退出后仍由宿主持有的句柄和读端。
func (s *toolStreams) close() {
	s.closeInherited()
	for _, reader := range s.readers {
		_ = reader.Close()
	}
}

// copyOutput 并发排空各输出管道，避免一个流阻塞另一个流。所有复制任务结束后，
// 结果通道只发送一次合并后的错误。
func (s *toolStreams) copyOutput() <-chan error {
	result := make(chan error, 1)
	collected := make(chan error, len(s.readers))
	for i, reader := range s.readers {
		go func() {
			defer reader.Close()
			_, err := io.Copy(s.writers[i], reader)
			collected <- err
		}()
	}
	go func() {
		var err error
		for range s.readers {
			err = errors.Join(err, <-collected)
		}
		result <- err
	}()
	return result
}
