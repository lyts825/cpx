package platform

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func runConfinedGenerator(ctx context.Context, cmd *exec.Cmd, tools, input, output string) error {
	metadata := []string{`(literal "/usr")`, `(literal "/System")`, `(literal "/")`}
	for dir := filepath.Dir(output); dir != "/"; dir = filepath.Dir(dir) {
		metadata = append(metadata, "(literal "+strconv.Quote(dir)+")")
	}
	profile := `(version 1)
(deny default)
(allow process-exec (literal ` + strconv.Quote(cmd.Path) + `))
(allow file-read-metadata ` + strings.Join(metadata, " ") + `)
(allow file-read* (subpath "/System/Library") (subpath "/usr/lib")
  (subpath ` + strconv.Quote(tools) + `) (subpath ` + strconv.Quote(input) + `) (subpath ` + strconv.Quote(output) + `))
(allow file-write* (subpath ` + strconv.Quote(output) + `))
(allow sysctl-read)
(allow signal (target self))`
	cmd.Args = append([]string{darwinToolSandbox, "-p", profile, cmd.Path}, cmd.Args[1:]...)
	cmd.Path = darwinToolSandbox
	err := RunCommand(ctx, cmd)
	var status *exec.ExitError
	if err != nil && ctx.Err() == nil && (cmd.Process == nil || errors.As(err, &status) && status.ExitCode() == 71) {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: macOS native generator isolation is unavailable: %w", err)
	}
	return err
}

func generatorRuntimeEnvironment(tools string) []string {
	return []string{"DYLD_LIBRARY_PATH=" + tools}
}
