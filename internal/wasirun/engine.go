package wasirun

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"golang.org/x/sys/cpu"
)

// Engine 表示宿主执行偏好，不参与构建或锁文件的键计算。
type Engine string

// 自动模式按模块和运行条件选择执行方式。解释与编译模式表达调用方的偏好，
// 共享内存模块还受引擎能力约束。
const (
	Auto        Engine = "auto"
	Interpreter Engine = "interpreter"
	Compiler    Engine = "compiler"
)

// Valid 只接受显式列出的引擎名。选项未填写的情形由运行入口单独处理。
func (e Engine) Valid() bool {
	return e == Auto || e == Interpreter || e == Compiler
}

// executionPlan 将宿主编译并行度与应用线程配额分开。
// 并发测试可进一步限制每个程序的编译任务数。
type executionPlan struct {
	engine  Engine
	workers int
}

// planExecution 结合用户偏好、模块形态和剩余时间选择引擎，
// 再按可用 CPU 和代码量估算编译并行度。
func (p *program) planExecution(ctx context.Context, opt Options, a *access) executionPlan {
	// 共享内存指令依赖编译引擎，即使应用只允许使用一个线程也一样。
	if p.manifest.Threads == nil && opt.Engine != Compiler &&
		(opt.Engine == Interpreter || !p.worthCompiling(ctx, opt.Args, a)) {
		return executionPlan{engine: Interpreter}
	}
	cores := runtime.GOMAXPROCS(0)
	if opt.CompilerWorkers > 0 {
		cores = min(cores, opt.CompilerWorkers)
	}
	// 每个工作线程都要创建编译器。小命令按代码量减少启动开销，
	// 大型 libc++ 模块则限制同时驻留的编译器数量。
	const bytesPerWorker = 24 << 10
	workers := min(cores, 6, p.shape.functions, (p.shape.codeBytes+bytesPerWorker-1)/bytesPerWorker)
	return executionPlan{engine: Compiler, workers: max(workers, 1)}
}

// worthCompiling 估计一次运行能否抵消编译开销。时间不足或代码过大时优先解释执行，
// 读取已授权文件时还会参考输入规模。单线程应用可以显式选择引擎。
func (p *program) worthCompiling(ctx context.Context, args []string, a *access) bool {
	if deadline, timed := ctx.Deadline(); timed && time.Until(deadline) < 100*time.Millisecond {
		return false
	}
	const compact, batch = 64 << 10, 512 << 10
	if p.shape.codeBytes > batch {
		return false
	}
	imports := p.manifest.Imports
	if slices.Contains(imports, "path_open") && slices.Contains(imports, "fd_read") && len(a.roots) > 0 {
		return a.batchInput(ctx)
	}
	// 支持参数的短命令在无参数时常常只打印帮助或运行内置示例。
	return p.shape.codeBytes <= compact && (len(args) != 0 || !slices.Contains(imports, "args_get"))
}

// runSingle 在单个实例中执行入口。仅当自动选择的编译器不可用时才允许回退，
// 显式要求编译或其他错误均直接返回。
func (p *program) runSingle(ctx context.Context, config wazero.ModuleConfig, data []byte, plan executionPlan, requested Engine) error {
	if plan.engine == Compiler {
		err := p.translate(ctx, plan, data)
		if err != nil && (requested == Compiler || !errors.Is(err, errCompilerUnavailable)) {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 如果翻译期间无法分配可执行内存，就用同一份已验证字节重建先前释放的解释器代码。
	if p.mod == nil {
		mod, err := p.rt.CompileModule(ctx, data)
		if err != nil {
			return err
		}
		p.mod = mod
	}
	_, err := p.rt.InstantiateModule(ctx, p.mod, config)
	return err
}

// translate 保留原来的 WASI 宿主以便回退，先释放应用的解释器代码，再生成本机代码。
// 编译成功后才整体切换运行时，避免两份大型应用代码同时驻留。
func (p *program) translate(ctx context.Context, plan executionPlan, data []byte) error {
	rt, err := compilerRuntime(ctx, false)
	if err != nil {
		return err
	}
	if err := p.mod.Close(ctx); err != nil {
		_ = rt.Close(context.Background())
		return err
	}
	p.mod = nil
	mod, err := compileNative(plan.compileContext(ctx), rt, data)
	if err != nil {
		_ = rt.Close(context.Background())
		return err
	}
	_ = p.close()
	p.rt, p.mod = rt, mod
	return nil
}

// compileContext 仅在需要并行编译时向上下文附加工作线程数，单任务沿用引擎默认路径。
func (p executionPlan) compileContext(ctx context.Context) context.Context {
	if p.workers > 1 {
		return experimental.WithCompilationWorkers(ctx, p.workers)
	}
	return ctx
}

// errCompilerUnavailable 标记宿主缺少编译条件的错误，自动模式据此决定是否可以回退。
var errCompilerUnavailable = errors.New("TARGET_UNSUPPORTED: WASI compiler unavailable")

// compilerRuntime 检查宿主架构并创建编译运行时。仅在创建和编译阶段捕获异常，
// 应用开始执行后即使首条指令也可能产生外部影响，不能重启执行。
func compilerRuntime(ctx context.Context, threads bool) (rt wazero.Runtime, err error) {
	if runtime.GOARCH != "amd64" || !cpu.X86.HasSSE41 {
		return nil, fmt.Errorf("%w: x86-64 with SSE4.1 required", errCompilerUnavailable)
	}
	defer func() {
		if why := recover(); why != nil {
			err = fmt.Errorf("%w: %v", errCompilerUnavailable, why)
		}
		if err != nil && rt != nil {
			_ = rt.Close(context.Background())
			rt = nil
		}
	}()
	cfg := wazero.NewRuntimeConfigCompiler()
	if threads {
		cfg = cfg.WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesThreads)
	}
	rt = wazero.NewRuntimeWithConfig(ctx, cfg.WithMemoryLimitPages(maxMemoryPages).WithCloseOnContextDone(true))
	if !threads {
		_, err = wasi_snapshot_preview1.Instantiate(ctx, rt)
	}
	return rt, err
}

// compileNative 把编译阶段的 panic 转换为编译器不可用错误。
// 正常返回的模块校验错误保持原样。
func compileNative(ctx context.Context, rt wazero.Runtime, data []byte) (mod wazero.CompiledModule, err error) {
	defer func() {
		if why := recover(); why != nil {
			err = fmt.Errorf("%w: %v", errCompilerUnavailable, why)
		}
	}()
	return rt.CompileModule(ctx, data)
}
