package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"cpx/internal/wasirun"
)

func (o options) vmOptions() bool {
	return o.timeout > 0 || o.wasiOnlyOptions()
}

func (o options) wasiOnlyOptions() bool {
	return o.values["engine"] != "" || o.maxThreads > 0 || o.hasGrants()
}

func (o options) hasGrants() bool {
	return len(o.grants.Env)+len(o.grants.Read)+len(o.grants.Write)+len(o.grants.Manage) > 0
}

func runWASI(ctx context.Context, file string, o options, out, errOut io.Writer) error {
	target, err := wasirun.RunTarget(ctx, file, wasirun.Options{
		Engine: wasirun.Engine(o.values["engine"]),
		Args:   o.forward, Stdin: os.Stdin, Stdout: out, Stderr: errOut, Timeout: o.timeout, MaxThreads: o.maxThreads, Grants: o.grants, PolicyFile: os.Getenv("CPX_WASI_POLICY"),
	})
	if err != nil {
		return &TargetError{Triple: target, Subject: filepath.Base(file), cause: err}
	}
	return nil
}
