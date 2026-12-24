// Command kaede-vm 直接检查或运行可移植模块，无需工程、缓存或编译器。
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

	"kaede/internal/notices"
	"kaede/internal/version"
	"kaede/internal/wasirun"
)

// main 等 run 释放信号监听后再退出，避免 os.Exit 跳过清理。
func main() { os.Exit(run()) }

// run 解析宿主选项并限制执行时间和线程数。检查模式只输出模块清单，
// 执行模式再把授权和程序参数交给 WASI 运行时。
func run() int {
	opt := wasirun.Options{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, PolicyFile: os.Getenv("KAEDE_WASI_POLICY")}
	inspect := flag.Bool("inspect", false, "print module requirements without invoking it")
	engine := flag.String("engine", string(wasirun.Auto), "WASI execution engine: auto, interpreter or compiler")
	showVersion := flag.Bool("version", false, "print version")
	licenses := flag.Bool("licenses", false, "print third-party notices")
	flag.DurationVar(&opt.Timeout, "timeout", 30*time.Second, "execution time limit")
	flag.IntVar(&opt.MaxThreads, "max-threads", wasirun.DefaultThreads, fmt.Sprintf("maximum simultaneous threads including main (1-%d)", wasirun.MaxThreads))
	// 同类授权可重复指定。允许写入与允许重命名、删除分别收集，
	// 由运行时结合模块声明和宿主策略检查。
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
		fmt.Println("kaede-vm", version.String(), wasirun.Target, wasirun.ThreadsTarget)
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
		fmt.Fprintln(os.Stderr, "usage: kaede-vm [flags] FILE.wasm [--] [arguments...]")
		return 2
	}
	// 文件名之后的选项属于模块，最多去掉一个用于分隔的双连字符。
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
	// 只透传可用一个字节表示的模块退出码。超出范围时保留诊断，
	// 避免截断后把失败报告成成功。
	var exit *wasirun.ExitError
	if errors.As(err, &exit) && exit.Code <= 255 {
		return int(exit.Code)
	}
	fmt.Fprintln(os.Stderr, err)
	return 5
}
