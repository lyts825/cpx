package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"kaede/internal/platform"
	"kaede/internal/version"
)

// daemonCommand 按缓存目录选取本机服务端点。serve 在当前进程监听，
// 其余操作作为客户端启动、查询或停止服务，并统一输出状态。
func daemonCommand(ctx context.Context, parent command, args []string, inv Invocation, out io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		commandHelp(out, parent, inv.Color, len(args) == 1 && args[0] == "--help")
		return nil
	}
	sub, ok := lookupSubcommand(parent, args[0])
	if !ok {
		return withHint(usageError("daemon 未知子命令 %q", args[0]), suggestSubcommand("daemon", args[0], subcommandNames(parent)))
	}
	o, err := parse(sub, args[1:])
	if err != nil {
		return err
	}
	if o.help {
		commandHelp(out, sub, inv.Color, o.helpLong)
		return nil
	}
	if len(o.positional) > 0 {
		return usageError("用法 kaede %s", sub.usage)
	}
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	e, err := localEndpoint(cache)
	if err != nil {
		return phase("DAEMON_UNAVAILABLE", err)
	}
	exe := inv.Executable
	if exe == "" {
		exe, err = os.Executable()
		if err != nil {
			return err
		}
	}
	if sub.name == "serve" {
		return phase("DAEMON_UNAVAILABLE", e.serve(ctx, exe))
	}
	var status daemonStatus
	switch sub.name {
	case "start":
		status, err = e.start(ctx, exe)
	case "status", "stop":
		status, err = e.status(ctx, sub.name)
	}
	if err != nil {
		return phase("DAEMON_UNAVAILABLE", err)
	}
	if o.values["json"] != "" {
		return writeJSON(out, status)
	}
	if !status.Running {
		_, err = fmt.Fprintln(out, "本机常驻构建服务已停止")
		return err
	}
	_, err = fmt.Fprintf(out, "本机常驻构建服务运行中（%s %s，PID %d）\n缓存目录 %s\n已处理 %d 次构建，正在处理 %d 次，缓存 %d 份预处理结果，复用 %d 次\n",
		status.Edition, status.Version, status.PID, status.Cache, status.Builds, status.Active, status.Headers, status.Reused)
	return err
}

// status 查询或请求停止服务。服务不存在视为已停止，
// 收到停止响应后还要等到生命周期租约释放，确保可安全重启。
func (e daemonEndpoint) status(ctx context.Context, operation string) (daemonStatus, error) {
	r, err := e.call(ctx, daemonRequest{Operation: operation}, io.Discard, io.Discard)
	if errors.Is(err, errDaemonStopped) {
		return daemonStatus{Cache: e.cache, Edition: version.Edition, Version: version.String()}, nil
	}
	if err != nil {
		return daemonStatus{}, err
	}
	if r.Status == nil {
		return daemonStatus{}, errors.New("常驻服务状态响应缺失")
	}
	if operation == "stop" {
		release, err := platform.LeaseFile(ctx, e.lease, platform.ExclusiveLease)
		if err != nil {
			return daemonStatus{}, err
		}
		if err := release(); err != nil {
			return daemonStatus{}, err
		}
	}
	return *r.Status, nil
}

// start 先尝试复用已有实例，再启动独立子进程。通过状态请求确认就绪，
// 直到服务可用、进程退出、超时或调用方取消。
func (e daemonEndpoint) start(ctx context.Context, exe string) (daemonStatus, error) {
	status, err := e.status(ctx, "status")
	if err != nil || status.Running {
		return status, err
	}
	cmd := exec.Command(exe, "daemon", "serve", "--cache-dir", e.cache)
	cmd.Dir = e.dir
	platform.Detach(cmd)
	// 子进程不继承控制终端、输入流或调用方管道。取得生命周期租约并能通过端点认证后，
	// 才算启动成功。
	if err := cmd.Start(); err != nil {
		return status, err
	}
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	ticker := time.NewTicker(35 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			status, err = e.status(ctx, "status")
			if err == nil && status.Running {
				return status, nil
			}
		case reason := <-finished:
			// 同时启动的另一个客户端可能已抢先建立服务。即使本次子进程退出，
			// 也先检查能否使用已运行的实例。
			if active, err := e.status(ctx, "status"); err == nil && active.Running {
				return active, nil
			}
			return status, fmt.Errorf("常驻服务启动失败（%v），可执行 kaede daemon serve 查看原因", reason)
		case <-timer.C:
			_ = cmd.Process.Kill()
			return status, fmt.Errorf("常驻服务启动超时，请执行 kaede daemon serve 查看原因")
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return status, ctx.Err()
		}
	}
}

// daemonBuildCommand 将构建参数、工作目录和环境身份发送给本机服务。
// 服务端返回的构建错误保留自身诊断码，连接故障另归为服务不可用。
func daemonBuildCommand(ctx context.Context, inv Invocation, o options, out, errOut io.Writer) error {
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	e, err := localEndpoint(cache)
	if err != nil {
		return phase("DAEMON_UNAVAILABLE", err)
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	identity, err := daemonIdentity(inv.Executable)
	if err != nil {
		return err
	}
	req := daemonRequest{Operation: "build", Args: inv.Args[1:], Dir: dir, Environment: daemonEnvironment(), Identity: identity, Color: inv.Color, DiagnosticJSON: inv.JSON, ResultJSON: inv.ResultJSON}
	r, err := e.call(ctx, req, out, errOut)
	if errors.Is(err, errDaemonStopped) {
		return withHint(phase("DAEMON_UNAVAILABLE", err), "先用相同的缓存目录运行 kaede daemon start，或去掉 --daemon 进行普通构建")
	}
	if r.Code == "" && err != nil {
		return phase("DAEMON_UNAVAILABLE", err)
	}
	return err
}
