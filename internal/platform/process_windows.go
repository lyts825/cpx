package platform

import (
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// startCommand 用作业对象管理子进程及其后代。
// 返回的两个回调分别用于终止整个作业和释放宿主句柄。
func startCommand(cmd *exec.Cmd) (terminate func() error, release func(), err error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("create process job: %w", err)
	}
	closeJob := func() { _ = windows.CloseHandle(job) }
	var attrs syscall.SysProcAttr
	if cmd.SysProcAttr != nil {
		attrs = *cmd.SysProcAttr
	}
	// 先挂起初始线程，确保在子进程有机会创建后代之前将其纳入作业。
	attrs.CreationFlags |= windows.CREATE_SUSPENDED
	cmd.SysProcAttr = &attrs
	if err := cmd.Start(); err != nil {
		closeJob()
		return nil, nil, err
	}
	pid := uint32(cmd.Process.Pid)
	if err := attachAndResume(job, pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		closeJob()
		return nil, nil, err
	}
	return func() error { return windows.TerminateJobObject(job, 1) }, closeJob, nil
}

// attachAndResume 按进程号打开仍挂起的进程，成功加入作业后才允许执行。
// 失败由调用方终止并回收该进程。
func attachAndResume(job windows.Handle, pid uint32) error {
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return fmt.Errorf("open suspended process: %w", err)
	}
	defer windows.CloseHandle(process)
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		return fmt.Errorf("assign process to job: %w", err)
	}
	if err := resumeInitialThread(pid); err != nil {
		return fmt.Errorf("resume suspended process: %w", err)
	}
	return nil
}

// resumeInitialThread 从线程快照定位目标进程的初始线程，并以恢复所需的权限重新打开句柄。
func resumeInitialThread(pid uint32) error {
	// os/exec 已关闭创建时返回的线程句柄。进程仍处于挂起状态，
	// 可在恢复前按所属进程号查找初始线程。
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID == pid {
			thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
			if err != nil {
				return err
			}
			defer windows.CloseHandle(thread)
			_, err = windows.ResumeThread(thread)
			return err
		}
		entry.Size = uint32(unsafe.Sizeof(entry))
	}
	return err
}
