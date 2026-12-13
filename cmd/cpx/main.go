package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"cpx/internal/cli"
	"cpx/internal/envshim"
	"cpx/internal/model"
	"cpx/internal/wasirun"
)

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
	stop()
	if err != nil {
		code, status := cli.Classify(err)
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
