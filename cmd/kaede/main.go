// Command kaede 管理工程依赖、构建和运行。入口统一处理信号、诊断格式和进程退出码。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"kaede/internal/cli"
	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/wasirun"
)

// main 先根据启动文件名识别环境代理。代理需要完整的 argv，
// 若先解析 cpx 选项，就会误读本应传给编译器或其他工具的参数。
func main() {
	if envshim.IsShimInvocation(os.Args[0]) {
		os.Exit(envshim.Main(os.Args))
	}
	inv, err := cli.ParseInvocation(os.Args[1:])
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if err == nil {
		inv.Executable, _ = os.Executable()
		err = inv.RunContext(ctx, os.Stdout, os.Stderr)
	}
	// 下面的错误路径会直接调用 os.Exit，必须在退出前解除信号监听。
	stop()
	if err != nil {
		code, status := cli.Classify(err)
		// 全局 JSON 诊断适用于所有错误。仅要求结果为 JSON 时，
		// 预编译包不兼容仍需输出机器可读的差异，其他错误沿用文本格式。
		if inv.JSON || inv.ResultJSON && code == "PREBUILT_INCOMPATIBLE" {
			failure := diagnostic{
				Code:   code,
				Host:   model.HostTarget(),
				Detail: err.Error(),
				Hint:   cli.ExtractHint(err, code),
			}
			if len(inv.Args) != 0 {
				failure.Command = inv.Args[0]
			}
			var target *cli.TargetError
			if errors.As(err, &target) {
				failure.Target = target.Triple
				failure.Subject = target.Subject
			}
			var mismatch *model.PrebuiltMismatch
			if errors.As(err, &mismatch) {
				failure.Compatibility = mismatch
			}
			// 保留子程序自己的退出信息。原生进程因信号终止时没有普通退出码，
			// 额外记录系统状态，便于调用方区分程序失败和外部终止。
			var child *exec.ExitError
			var guest *wasirun.ExitError
			if errors.As(err, &guest) {
				exit := int(guest.Code)
				failure.ChildExit = &exit
			}
			if errors.As(err, &child) {
				exit := child.ExitCode()
				failure.ChildExit = &exit
				if exit < 0 {
					failure.ChildStatus = child.ProcessState.String()
				}
			}
			_ = json.NewEncoder(os.Stderr).Encode(failure)
		} else {
			cli.FormatDiagnostic(os.Stderr, err, inv.Color)
		}
		os.Exit(status)
	}
}

// diagnostic 是写入标准错误的结构化诊断。Host 表示运行 cpx 的主机，
// Target 和 Subject 分别标识目标平台与构建对象。ChildExit 为空表示未取得子程序退出码。
type diagnostic struct {
	Compatibility *model.PrebuiltMismatch `json:"compatibility,omitempty"`
	Code          string                  `json:"code"`
	Command       string                  `json:"command,omitempty"`
	Host          string                  `json:"host,omitempty"`
	Target        string                  `json:"target,omitempty"`
	Subject       string                  `json:"subject,omitempty"`
	Detail        string                  `json:"detail"`
	Hint          string                  `json:"hint,omitempty"`
	ChildExit     *int                    `json:"child_exit,omitempty"`
	ChildStatus   string                  `json:"child_status,omitempty"`
}
