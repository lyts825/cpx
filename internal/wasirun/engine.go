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

// Engine is a host execution preference, never part of a build or lock key.
type Engine string

const (
	Auto        Engine = "auto"
	Interpreter Engine = "interpreter"
	Compiler    Engine = "compiler"
)

func (e Engine) Valid() bool {
	return e == Auto || e == Interpreter || e == Compiler
}

// executionPlan separates guest concurrency from host compilation work.
// The latter is bounded again for concurrently running test programs.
type executionPlan struct {
	engine  Engine
	workers int
}

func (p *program) planExecution(ctx context.Context, opt Options, a *access) executionPlan {
	// Shared-memory code always requires the compiler.
	if p.manifest.Threads == nil && opt.Engine != Compiler &&
		(opt.Engine == Interpreter || !p.worthCompiling(ctx, opt.Args, a)) {
		return executionPlan{engine: Interpreter}
	}
	cores := runtime.GOMAXPROCS(0)
	if opt.CompilerWorkers > 0 {
		cores = min(cores, opt.CompilerWorkers)
	}
	// Each worker creates a compiler. Limit startup overhead on small
	// commands and cap concurrent compiler state for large libc++ modules.
	const bytesPerWorker = 24 << 10
	workers := min(cores, 6, p.shape.functions, (p.shape.codeBytes+bytesPerWorker-1)/bytesPerWorker)
	return executionPlan{engine: Compiler, workers: max(workers, 1)}
}

// Weigh one-shot startup against execution cost. These are hints only: a
// caller can select either engine without rebuilding the application.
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
	// A compact command that accepts arguments but received none often
	// just prints its usage or a small built-in example.
	return p.shape.codeBytes <= compact && (len(args) != 0 || !slices.Contains(imports, "args_get"))
}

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
	// If executable memory became unavailable during translation, rebuild
	// only the discarded interpreter code, from the same verified bytes.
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

// Retain only the original WASI host while translating. Compiling a large
// command should not keep both engines' generated guest code live at once.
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

func (p executionPlan) compileContext(ctx context.Context) context.Context {
	if p.workers > 1 {
		return experimental.WithCompilationWorkers(ctx, p.workers)
	}
	return ctx
}

var errCompilerUnavailable = errors.New("TARGET_UNSUPPORTED: WASI compiler unavailable")

// Only recover while creating or compiling code. Never re-enter a guest after
// it has started: its first instruction may already have observable effects.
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

func compileNative(ctx context.Context, rt wazero.Runtime, data []byte) (mod wazero.CompiledModule, err error) {
	defer func() {
		if why := recover(); why != nil {
			err = fmt.Errorf("%w: %v", errCompilerUnavailable, why)
		}
	}()
	return rt.CompileModule(ctx, data)
}
