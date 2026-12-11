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

const securityCapabilitiesAttribute = 0x00020009

type toolSecurityCapabilities struct {
	sid          *windows.SID
	capabilities *windows.SIDAndAttributes
	count        uint32
	reserved     uint32
}

// RunToolCommand cannot safely infer the inputs of an arbitrary Windows
// command. The build stage uses WindowsToolSandbox.Run after staging inputs.
// Application and test execution still use RunCommand.
func RunToolCommand(ctx context.Context, _ *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return toolSandboxUnavailable("start Windows tool", errors.New("native tools require a staged AppContainer session"))
}

// Run starts a native tool only inside this session's AppContainer. A job
// owns the child and its descendants from before the child's initial resume.
func (s *WindowsToolSandbox) Run(ctx context.Context, cmd *exec.Cmd) error {
	return s.run(ctx, cmd, false)
}

func (s *WindowsToolSandbox) runGenerator(ctx context.Context, cmd *exec.Cmd) error {
	return s.run(ctx, cmd, true)
}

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

func (s *WindowsToolSandbox) runToolProcess(ctx context.Context, cmd *exec.Cmd, dir string, generator bool) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return toolSandboxUnavailable("create Windows tool job", err)
	}
	defer windows.CloseHandle(job)
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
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
	// A failed attachment or verification must never allow the child to run.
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
	// Close any remaining descendants before waiting for inherited pipes.
	terminateErr := windows.TerminateJobObject(job, 1)
	copyErr := <-copied
	if waitErr == nil && !state.Success() {
		waitErr = &exec.ExitError{ProcessState: state}
	}
	return errors.Join(ctx.Err(), waitErr, terminateErr, copyErr)
}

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

func (s *WindowsToolSandbox) toolEnvironment(entries []string) []uint16 {
	values := map[string]string{"TEMP": filepath.Join(s.Drive, "work"), "TMP": filepath.Join(s.Drive, "work")}
	// Windows uses these to construct the AppContainer profile environment.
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

type toolStreams struct {
	handles []windows.Handle
	readers []*os.File
	writers []io.Writer
}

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

func (s *toolStreams) closeInherited() {
	for _, handle := range s.handles {
		_ = windows.CloseHandle(handle)
	}
	s.handles = nil
}

func (s *toolStreams) close() {
	s.closeInherited()
	for _, reader := range s.readers {
		_ = reader.Close()
	}
}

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
