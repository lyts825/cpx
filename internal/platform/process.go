package platform

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// RunCommand 启动命令并在取消时尽可能终止整个进程组。调用方应使用同一上下文创建 cmd，
// 不可取消的上下文直接走标准执行路径。
func RunCommand(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Done() == nil {
		return cmd.Run()
	}
	// 主进程可能已经退出，后代进程却仍持有标准流。由下方回调统一终止进程组，
	// 并限制等待继承管道关闭的时间。
	cmd.Cancel = nil
	cmd.WaitDelay = time.Second
	terminate, release, err := startCommand(cmd)
	if err != nil {
		return errors.Join(ctx.Err(), err)
	}
	defer release()
	stopped := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { stopped <- terminate() })
	err = cmd.Wait()
	// 若已来不及阻止取消回调，必须等它完成后再释放进程组资源，并将终止错误一并返回。
	if stop() {
		return err
	}
	return errors.Join(ctx.Err(), err, <-stopped)
}
