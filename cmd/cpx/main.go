package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"cpx/internal/cli"
	"cpx/internal/model"
)

func main() {
	inv, err := cli.ParseInvocation(os.Args[1:])
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if err == nil {
		inv.Executable, _ = os.Executable()
		err = inv.RunContext(ctx, os.Stdout, os.Stderr)
	}
	stop()
	if err != nil {
		code, status := cli.Classify(err)
		if inv.JSON {
			failure := diagnostic{Code: code, Host: model.HostTarget(), Detail: err.Error()}
			if len(inv.Args) != 0 {
				failure.Command = inv.Args[0]
			}
			var target *cli.TargetError
			if errors.As(err, &target) {
				failure.Target = target.Triple
				failure.Subject = target.Subject
			}
			var child *exec.ExitError
			if errors.As(err, &child) {
				exit := child.ExitCode()
				failure.ChildExit = &exit
				if exit < 0 {
					failure.ChildStatus = child.ProcessState.String()
				}
			}
			_ = json.NewEncoder(os.Stderr).Encode(failure)
		} else {
			fmt.Fprintf(os.Stderr, "cpx [%s] %s。%s\n", code, cli.DiagnosticSummary(code), strings.TrimPrefix(err.Error(), code+": "))
		}
		os.Exit(status)
	}
}

type diagnostic struct {
	Code        string `json:"code"`
	Command     string `json:"command,omitempty"`
	Host        string `json:"host,omitempty"`
	Target      string `json:"target,omitempty"`
	Subject     string `json:"subject,omitempty"`
	Detail      string `json:"detail"`
	ChildExit   *int   `json:"child_exit,omitempty"`
	ChildStatus string `json:"child_status,omitempty"`
}
