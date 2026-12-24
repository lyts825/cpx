package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"kaede/internal/build"
	"kaede/internal/bundle"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
	"kaede/internal/wasirun"
)

// productRunner 汇集运行程序和测试共用的工具链、参数、WASI 授权及已准备模块。
// 每个并发测试另行传入自己的目录和输入输出。
type productRunner struct {
	executable      string
	grants          wasirun.Grants
	maxThreads      int
	engine          wasirun.Engine
	prepared        *wasirun.PreparedModules
	compilerWorkers int
	root, target    string
	tools           *toolchain.Tools
	args            []string
}

// execute 先为构建产物创建可运行的分发目录，持有租约直到执行结束。
// 超时和返回的运行耗时从打包完成后开始计算。
func (r productRunner) execute(ctx context.Context, name string, p build.Product, dir string, stdin io.Reader, timeout time.Duration, out, errOut io.Writer) (path string, elapsed time.Duration, resultErr error) {
	path, release, err := bundle.CreateLeasedContext(ctx, r.root, r.target, p, r.tools)
	if err != nil {
		return p.Path, 0, phase("BUNDLE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	started := time.Now()
	if platform.IsWASI(r.target) {
		err := wasirun.Run(ctx, path, wasirun.Options{
			Args: r.args, Stdin: stdin, Stdout: out, Stderr: errOut,
			Grants: r.grants, Timeout: timeout, MaxThreads: r.maxThreads,
			PolicyFile: os.Getenv("KAEDE_WASI_POLICY"), RequireManifest: true,
			Engine: r.engine, Prepared: r.prepared, CompilerWorkers: r.compilerWorkers,
		})
		return path, time.Since(started), err
	}
	child := exec.CommandContext(ctx, path, r.args...)
	child.Dir, child.Stdin = dir, stdin
	child.Stdout, child.Stderr = out, errOut
	child.Env = bundle.RunEnvironment(child.Environ(), r.target)
	// 在 PATH 之外启动的 cpx 也能由宿主脚本通过 KAEDE_EXECUTABLE 找回。WASI 分支已提前返回，
	// 只接收显式授权的环境变量。
	if r.executable != "" {
		child.Env = append(child.Env, "KAEDE_EXECUTABLE="+r.executable)
	}
	releasePaths, err := platform.PrepareProcessPaths(child, "")
	if err != nil {
		return path, time.Since(started), phase(nativeFailureCode(name), err)
	}
	if releasePaths != nil {
		defer releaseAfter(&resultErr, releasePaths)
	}
	if err := platform.RunCommand(ctx, child); err != nil {
		if timeout > 0 && errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("测试超过 %s: %w", timeout, err)
		}
		return path, time.Since(started), phase(nativeFailureCode(name), fmt.Errorf("%s (%s): %w", p.Name, path, err))
	}
	return path, time.Since(started), nil
}

// testResult 保存单个测试的输出和执行状态。退出码使用指针区分正常退出零与没有退出码，
// failure 只用于进程内错误传递。
type testResult struct {
	Package  string `json:"package"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Status   string `json:"status"`
	Duration int64  `json:"duration_ms"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode *int   `json:"exit_code,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Error    string `json:"error,omitempty"`
	failure  error
}

// testReport 以固定顺序汇总各目标的测试结果，
// 附带本次目标平台、配置和可选的本机编译器身份。
type testReport struct {
	Compiler        *toolchain.Candidate `json:"compiler,omitempty"`
	ToolchainDigest string               `json:"toolchain_digest,omitempty"`
	Command         string               `json:"command"`
	Target          string               `json:"target"`
	Profile         string               `json:"profile"`
	Passed          int                  `json:"passed"`
	Failed          int                  `json:"failed"`
	Skipped         int                  `json:"skipped"`
	Duration        int64                `json:"duration_ms"`
	Tests           []testResult         `json:"tests"`
}

// runTests 按包名和测试名预排结果，再由有限数量的工作协程领取任务。
// 最终汇报和首个失败的选择不依赖并发完成顺序。
func runTests(ctx context.Context, runner productRunner, products []build.Product, profile string, started time.Time, o options, out, errOut io.Writer) (string, error) {
	ordered := slices.Clone(products)
	slices.SortFunc(ordered, func(a, b build.Product) int {
		if n := strings.Compare(a.Package, b.Package); n != 0 {
			return n
		}
		return strings.Compare(a.Name, b.Name)
	})
	report := testReport{Command: "test", Target: runner.target, Profile: profile, Tests: make([]testResult, len(ordered))}
	if runner.tools != nil && runner.tools.Local != nil {
		report.Compiler, report.ToolchainDigest = runner.tools.Local, runner.tools.ID
	}
	// 先把全部目标标为跳过。仅构建、提前结束或取消时，未执行的目标仍会出现在报告中。
	for i, product := range ordered {
		report.Tests[i] = testResult{Package: product.Package, Name: product.Name, Path: product.Path, Status: "skipped"}
	}
	noRun := o.values["no-run"] != ""
	if !noRun {
		workers := min(len(ordered), max(1, o.jobs))
		if workers > 1 && platform.IsWASI(runner.target) {
			// 并行执行多个 WASI 测试时平分模块编译预算，避免每个测试都按整机并行度再启动编译任务。
			runner.compilerWorkers = max(1, runtime.GOMAXPROCS(0)/workers)
		}
		var stdin io.Reader
		// 只有串行且不限时的测试才接入终端输入。Unix 上限时测试需要独立进程组，
		// 控制终端输入会让它留在调用方的进程组中。
		if workers == 1 && o.timeout == 0 {
			stdin = os.Stdin
		}
		var group sync.WaitGroup
		var mu sync.Mutex
		next, stopped := 0, false
		for range workers {
			group.Go(func() {
				for {
					// 互斥锁只保护任务分配和停止标记。领取后独占对应结果槽位，执行期间不占锁。
					mu.Lock()
					if stopped || next == len(ordered) || ctx.Err() != nil {
						mu.Unlock()
						return
					}
					i := next
					next++
					mu.Unlock()
					result := runTest(ctx, runner, ordered[i], stdin, o.timeout)
					if result.failure != nil && o.values["fail-fast"] != "" {
						// 快速失败只阻止继续分派任务，已经开始的测试仍会收集自己的结果。
						mu.Lock()
						stopped = true
						mu.Unlock()
					}
					report.Tests[i] = result
				}
			})
		}
		group.Wait()
	}
	var firstFailure error
	var subject string
	for _, result := range report.Tests {
		switch result.Status {
		case "passed":
			report.Passed++
		case "failed":
			report.Failed++
			if firstFailure == nil {
				firstFailure, subject = result.failure, result.Name
			}
		default:
			report.Skipped++
		}
	}
	if firstFailure == nil && ctx.Err() != nil {
		firstFailure = phase("TEST_FAILED", ctx.Err())
	}
	duration := time.Since(started)
	report.Duration = duration.Milliseconds()
	if o.values["json"] != "" {
		return subject, errors.Join(firstFailure, writeJSON(out, report))
	}
	return subject, errors.Join(firstFailure, writeTestText(out, errOut, report, noRun, o.values["quiet"] != "", o.color, duration))
}

// runTest 隔离捕获单个测试的两个输出流，分别识别宿主进程和 WASI 模块的退出错误，
// 并独立记录是否超时。
func runTest(ctx context.Context, runner productRunner, product build.Product, stdin io.Reader, timeout time.Duration) testResult {
	var stdout, stderr bytes.Buffer
	path, elapsed, err := runner.execute(ctx, "test", product, product.Directory, stdin, timeout, &stdout, &stderr)
	result := testResult{Package: product.Package, Name: product.Name, Path: path, Status: "passed", Duration: elapsed.Milliseconds(),
		Stdout: stdout.String(), Stderr: stderr.String(), failure: err}
	if err == nil {
		code := 0
		result.ExitCode = &code
		return result
	}
	result.Status, result.Error = "failed", err.Error()
	result.TimedOut = errors.Is(err, context.DeadlineExceeded)
	var child *exec.ExitError
	var guest *wasirun.ExitError
	if errors.As(err, &guest) {
		code := int(guest.Code)
		result.ExitCode = &code
	}
	if errors.As(err, &child) {
		code := child.ExitCode()
		result.ExitCode = &code
	}
	return result
}

// writeTestText 按报告顺序回放每项测试的标准输出和错误输出。静默模式仅隐藏状态与汇总，
// 未运行时只列出产物路径。
func writeTestText(out, errOut io.Writer, report testReport, noRun, quiet bool, colorMode string, duration time.Duration) error {
	ui := newTerminalUI(out, colorMode)
	for _, result := range report.Tests {
		if _, err := io.WriteString(out, result.Stdout); err != nil {
			return err
		}
		if _, err := io.WriteString(errOut, result.Stderr); err != nil {
			return err
		}
		if quiet {
			continue
		}
		if result.Stdout != "" && !strings.HasSuffix(result.Stdout, "\n") {
			if _, err := fmt.Fprintln(out); err != nil {
				return err
			}
		}
		if noRun {
			if _, err := fmt.Fprintf(out, "test  %s  %s\n", result.Name, result.Path); err != nil {
				return err
			}
			continue
		}
		status := ui.boldGreen("PASS")
		switch result.Status {
		case "failed":
			if result.TimedOut {
				status = ui.boldRed("TIMEOUT")
			} else {
				status = ui.boldRed("FAIL")
			}
		case "skipped":
			status = ui.yellow("SKIP")
		}
		if _, err := fmt.Fprintf(out, "%s  %s  %s\n", status, result.Name, ui.dim(formatDuration(time.Duration(result.Duration)*time.Millisecond))); err != nil {
			return err
		}
	}
	if !quiet && !noRun {
		_, err := fmt.Fprintf(out, "测试通过 %d，失败 %d，耗时 %s。\n", report.Passed, report.Failed, ui.dim(formatDuration(duration)))
		return err
	}
	return nil
}
