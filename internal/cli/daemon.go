package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"cpx/internal/platform"
	"cpx/internal/version"
)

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
		return usageError("用法 cpx %s", sub.usage)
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

func (e daemonEndpoint) start(ctx context.Context, exe string) (daemonStatus, error) {
	status, err := e.status(ctx, "status")
	if err != nil || status.Running {
		return status, err
	}
	cmd := exec.Command(exe, "daemon", "serve", "--cache-dir", e.cache)
	cmd.Dir = e.dir
	platform.Detach(cmd)
	// No inherited terminal, stdin or pipes. The child reports readiness
	// through the authenticated endpoint, after acquiring its lifetime lease.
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
			if active, err := e.status(ctx, "status"); err == nil && active.Running {
				return active, nil
			}
			return status, fmt.Errorf("常驻服务启动失败（%v），可执行 cpx daemon serve 查看原因", reason)
		case <-timer.C:
			_ = cmd.Process.Kill()
			return status, fmt.Errorf("常驻服务启动超时，请执行 cpx daemon serve 查看原因")
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return status, ctx.Err()
		}
	}
}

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
		return withHint(phase("DAEMON_UNAVAILABLE", err), "先用相同的缓存目录运行 cpx daemon start，或去掉 --daemon 进行普通构建")
	}
	if r.Code == "" && err != nil {
		return phase("DAEMON_UNAVAILABLE", err)
	}
	return err
}
