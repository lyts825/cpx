package platform

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// RunCommand runs cmd and terminates its process group on cancellation when
// supported. Callers should construct cmd with the same context.
func RunCommand(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Done() == nil {
		return cmd.Run()
	}
	// Cancel the group even when the main child has exited and its descendants
	// still hold the standard streams. Bound the wait for inherited pipes.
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
	if stop() {
		return err
	}
	return errors.Join(ctx.Err(), err, <-stopped)
}
