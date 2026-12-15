// cpx-vm runs a portable application without a project, cache or compiler.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cpx/internal/notices"
	"cpx/internal/version"
	"cpx/internal/wasirun"
)

func main() { os.Exit(run()) }
func run() int {
	opt := wasirun.Options{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, PolicyFile: os.Getenv("CPX_WASI_POLICY")}
	inspect := flag.Bool("inspect", false, "print module requirements without invoking it")
	engine := flag.String("engine", string(wasirun.Auto), "WASI execution engine: auto, interpreter or compiler")
	showVersion := flag.Bool("version", false, "print version")
	licenses := flag.Bool("licenses", false, "print third-party notices")
	flag.DurationVar(&opt.Timeout, "timeout", 30*time.Second, "execution time limit")
	flag.IntVar(&opt.MaxThreads, "max-threads", wasirun.DefaultThreads, fmt.Sprintf("maximum simultaneous threads including main (1-%d)", wasirun.MaxThreads))
	for name, values := range map[string]*[]string{"allow-env": &opt.Grants.Env, "allow-dir": &opt.Grants.Read, "allow-write-dir": &opt.Grants.Write} {
		flag.Func(name, "grant a declared variable or SLOT=DIR", func(v string) error { *values = append(*values, v); return nil })
	}
	flag.Func("allow-manage-dir", "grant a declared SLOT=DIR for reading, writing, renaming and removing entries", func(v string) error {
		opt.Grants.Manage = append(opt.Grants.Manage, v)
		return nil
	})
	flag.Parse()
	if *licenses {
		if err := notices.Write(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 5
		}
		return 0
	}
	if *showVersion {
		fmt.Println("cpx-vm", version.String(), wasirun.Target, wasirun.ThreadsTarget)
		return 0
	}
	opt.Engine = wasirun.Engine(*engine)
	if !opt.Engine.Valid() {
		fmt.Fprintln(os.Stderr, "USAGE: engine must be auto, interpreter or compiler")
		return 2
	}
	if opt.MaxThreads < 1 || opt.MaxThreads > wasirun.MaxThreads {
		fmt.Fprintf(os.Stderr, "USAGE: max-threads must be between 1 and %d\n", wasirun.MaxThreads)
		return 2
	}
	if opt.Timeout <= 0 || opt.Timeout > time.Hour {
		fmt.Fprintln(os.Stderr, "USAGE: timeout must be positive and at most 1h")
		return 2
	}
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: cpx-vm [flags] FILE.wasm [--] [arguments...]")
		return 2
	}
	file := flag.Arg(0)
	opt.Args = flag.Args()[1:]
	if len(opt.Args) > 0 && opt.Args[0] == "--" {
		opt.Args = opt.Args[1:]
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var err error
	if *inspect {
		var m wasirun.Manifest
		m, err = wasirun.Inspect(ctx, file)
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(m)
		}
	} else {
		err = wasirun.Run(ctx, file, opt)
	}
	if err == nil {
		return 0
	}
	var exit *wasirun.ExitError
	if errors.As(err, &exit) && exit.Code <= 255 {
		return int(exit.Code)
	}
	fmt.Fprintln(os.Stderr, err)
	return 5
}
