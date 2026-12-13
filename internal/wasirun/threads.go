package wasirun

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/sys"
	"golang.org/x/sys/cpu"
)

const (
	DefaultThreads = 16 // total active instances, including the main thread
	MaxThreads     = 64
	threadEntry    = "wasi_thread_start"
	threadSpawn    = "thread-spawn"
)

// A thread group belongs to one invocation. Each execution agent has its own
// globals, stack, TLS initialization and function handles. Only linear memory
// and the WASI process context (including descriptors) are shared.
type threadGroup struct {
	ctx     context.Context
	stop    context.CancelCauseFunc
	rt      wazero.Runtime
	mod     wazero.CompiledModule
	slots   chan struct{}
	workers sync.WaitGroup
	next    atomic.Uint32
	refused atomic.Bool
	waits   waitRegistry
	files   processFiles
}

// Guest atomic and non-atomic accesses must use the machine memory model.
// In particular, wasi-libc spin locks mix plain loads and atomic CAS on
// the same address. Do not execute shared memory in the Go interpreter.
func threadRuntime(ctx context.Context) (rt wazero.Runtime, err error) {
	if runtime.GOARCH != "amd64" || !cpu.X86.HasSSE41 {
		return nil, fmt.Errorf("TARGET_UNSUPPORTED: WASI threads require x86-64 with SSE4.1")
	}
	// The compiler backend panics if the host forbids executable mappings.
	defer func() {
		if why := recover(); why != nil {
			err = fmt.Errorf("TARGET_UNSUPPORTED: cannot initialize the thread compiler: %v", why)
		}
	}()
	cfg := wazero.NewRuntimeConfigCompiler().WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesThreads)
	return wazero.NewRuntimeWithConfig(ctx, cfg.WithMemoryLimitPages(maxMemoryPages).WithCloseOnContextDone(true)), nil
}

func newThreadGroup(ctx context.Context, stop context.CancelCauseFunc, limit int) *threadGroup {
	return &threadGroup{ctx: ctx, stop: stop, slots: make(chan struct{}, limit-1)}
}

func (g *threadGroup) run(wasi api.Module, config wazero.ModuleConfig, data []byte, req ThreadRequirements, imported uint32) error {
	ctx := g.ctx
	rt, err := threadRuntime(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background())
	g.rt = rt
	// Reserve 1 for the initial thread. Guest TIDs must be positive and
	// strictly less than 2^29, independent of the host's thread IDs.
	g.next.Store(1)
	if err := g.compile(data, imported); err != nil {
		return err
	}
	// The provider stays open until all threads have left guest code. In
	// particular, its notify function must outlive cancellation of the guest.
	env, err := rt.InstantiateWithConfig(ctx, sharedModule(req.Minimum, req.Maximum), config.WithName("env").WithStartFunctions())
	if err != nil {
		return err
	}
	if err := g.installImports(env, wasi); err != nil {
		return err
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case <-done:
		case <-ctx.Done():
			g.waits.wake(env, done)
		}
	}()
	err = g.invoke("_start")
	if err == nil {
		err = sys.NewExitError(0)
	}
	g.stop(err)
	g.workers.Wait()
	close(done)
	<-finished
	err = context.Cause(ctx)
	var exit *sys.ExitError
	if g.refused.Load() && !errors.As(err, &exit) {
		return fmt.Errorf("WASI_RESOURCE_LIMIT: thread limit %d reached: %w", cap(g.slots)+1, err)
	}
	return err
}

func (g *threadGroup) invoke(entry string, args ...uint64) error {
	if err := g.ctx.Err(); err != nil {
		return err
	}
	// Only the compiler-generated module initialization runs implicitly.
	// _start must never execute twice, even when a worker calls thread-spawn.
	instance, err := g.rt.InstantiateModule(g.ctx, g.mod, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		return err
	}
	defer instance.Close(context.Background())
	_, err = instance.ExportedFunction(entry).Call(g.ctx, args...)
	return err
}

func (g *threadGroup) reserve() bool {
	if cap(g.slots) == 0 {
		return false
	}
	select {
	case g.slots <- struct{}{}:
		return true
	default:
	}
	// libc wakes pthread_join immediately before returning from the worker.
	// Let a joined instance finish its epilogue and hand back its slot. Never
	// block indefinitely: an active worker may itself be requesting a child.
	timer := time.NewTimer(20 * time.Millisecond)
	defer timer.Stop()
	select {
	case g.slots <- struct{}{}:
		return true
	case <-g.ctx.Done():
	case <-timer.C:
	}
	return false
}

func (g *threadGroup) spawn(arg uint32) uint32 {
	const failed = ^uint32(0)
	if g.ctx.Err() != nil {
		return failed
	}
	if !g.reserve() {
		// WASI threads uses a negative status for a failed spawn. This allows
		// pthread_create to report EAGAIN without terminating the application.
		g.refused.Store(true)
		return failed
	}
	if g.ctx.Err() != nil {
		<-g.slots
		return failed
	}
	tid := g.next.Add(1)
	if tid >= 1<<29 {
		<-g.slots
		g.refused.Store(true)
		return failed
	}
	g.workers.Add(1)
	go func() {
		defer g.workers.Done()
		defer func() { <-g.slots }()
		if err := g.invoke(threadEntry, uint64(tid), uint64(arg)); err != nil {
			g.stop(err)
		}
	}()
	return tid
}

// Route WASI calls through the memory provider to give every worker one
// process-wide file table. The default WASI implementation uses per-instance
// descriptors and is not safe for concurrent changes to that table.
func (g *threadGroup) installImports(env, wasi api.Module) error {
	_, err := g.rt.NewHostModuleBuilder("wasi").NewFunctionBuilder().WithFunc(g.spawn).Export(threadSpawn).Instantiate(g.ctx)
	if err != nil {
		return err
	}
	builder := g.rt.NewHostModuleBuilder(ABI)
	defs := wasi.ExportedFunctionDefinitions()
	seen := map[string]bool{}
	for _, imp := range g.mod.ImportedFunctions() {
		ns, name, _ := imp.Import()
		if ns != ABI || seen[name] {
			continue
		}
		seen[name] = true
		def := defs[name]
		fn := def.GoFunction()
		usesFiles := strings.HasPrefix(name, "fd_") || strings.HasPrefix(name, "path_") || name == "poll_oneoff"
		call := api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
			if name == "proc_exit" {
				exit := sys.NewExitError(uint32(stack[0]))
				g.stop(exit)
				panic(exit)
			}
			if usesFiles {
				unlock := g.files.acquire(name, stack)
				defer unlock()
			}
			if ctx.Err() != nil {
				panic(sys.NewExitError(sys.ExitCodeContextCanceled))
			}
			switch f := fn.(type) {
			case api.GoModuleFunction:
				f.Call(ctx, env, stack)
			case api.GoFunction:
				f.Call(ctx, stack)
			default:
				panic("missing WASI implementation: " + name)
			}
		})
		builder.NewFunctionBuilder().WithGoModuleFunction(call, def.ParamTypes(), def.ResultTypes()).Export(name)
	}
	_, err = builder.Instantiate(g.ctx)
	return err
}

// Protect the shared WASI descriptor table separately from file offsets.
// Never wait for a descriptor while holding the table lock. A blocked read
// retains its descriptor, but must let another thread open a different file.
type processFiles struct {
	table       sync.RWMutex
	descriptors [3 + 64]sync.Mutex
}

// Standard streams have dedicated locks. Bound the remaining lock count
// independently of guest-supplied descriptor numbers.
func (f *processFiles) stripe(fd uint32) uint32 {
	if fd < 3 {
		return fd
	}
	return 3 + (fd-3)%uint32(len(f.descriptors)-3)
}

func (f *processFiles) acquire(name string, stack []uint64) func() {
	switch name {
	case "path_open", "path_create_directory", "path_rename", "path_unlink_file", "path_remove_directory", "path_filestat_set_times":
		f.table.Lock()
		return f.table.Unlock
	case "poll_oneoff":
		f.table.RLock()
		return f.table.RUnlock
	}
	first := f.stripe(uint32(stack[0]))
	last := first
	if name == "fd_renumber" {
		other := f.stripe(uint32(stack[1]))
		first, last = min(first, other), max(first, other)
	}
	f.descriptors[first].Lock()
	if last != first {
		f.descriptors[last].Lock()
	}
	var table sync.Locker = f.table.RLocker()
	switch name {
	case "fd_close", "fd_renumber", "fd_fdstat_set_flags":
		table = &f.table
	}
	table.Lock()
	return func() {
		table.Unlock()
		if last != first {
			f.descriptors[last].Unlock()
		}
		f.descriptors[first].Unlock()
	}
}

// WASI calls the configured standard streams and clock only after resolving
// descriptors, inside fd_read, fd_write or poll_oneoff. Release the read lock
// for the blocking callback, then restore it before returning to WASI.
func (f *processFiles) pause() func() {
	if f == nil {
		return func() {}
	}
	f.table.RUnlock()
	return f.table.RLock
}

func appendBlock(out []byte, contents []byte) []byte {
	return append(binary.AppendUvarint(out, uint64(len(contents))), contents...)
}

// Match both declared limits. Starting above the linked heap end can make
// wasi-libc's allocator lose the unaccounted pages and fail to allocate TLS.
func sharedModule(minimum, maximum uint32) []byte {
	out := []byte("\x00asm\x01\x00\x00\x00")
	out = appendBlock(append(out, 1), []byte{1, 0x60, 1, 0x7f, 0}) // (i32) -> ()
	out = appendBlock(append(out, 3), []byte{1, 0})
	memory := binary.AppendUvarint([]byte{1, 3}, uint64(minimum))
	memory = binary.AppendUvarint(memory, uint64(maximum))
	out = appendBlock(append(out, 5), memory)
	out = appendBlock(append(out, 7), []byte("\x02\x06memory\x02\x00\x06notify\x00\x00"))
	// local.get 0, i32.const -1, memory.atomic.notify align=4, drop, end
	body := []byte{0, 0x20, 0, 0x41, 0x7f, 0xfe, 0, 2, 0, 0x1a, 0x0b}
	return appendBlock(append(out, 10), appendBlock([]byte{1}, body))
}
