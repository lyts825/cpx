package wasirun

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
)

type Options struct {
	RequireManifest bool
	Args            []string
	Stdin           io.Reader
	Stdout, Stderr  io.Writer
	Timeout         time.Duration
	MaxThreads      int
	Grants          Grants
	PolicyFile      string
}

type ExitError struct{ Code uint32 }

func (e *ExitError) Error() string {
	return fmt.Sprintf("WASI_EXEC_FAILED: application exited with status %d", e.Code)
}

func permitted(name string) bool {
	switch name {
	case "args_get", "args_sizes_get", "environ_get", "environ_sizes_get",
		"clock_res_get", "clock_time_get", "random_get", "proc_exit", "sched_yield", "poll_oneoff",
		"fd_advise", "fd_allocate", "fd_close", "fd_datasync", "fd_fdstat_get", "fd_fdstat_set_flags",
		"fd_fdstat_set_rights", "fd_filestat_get", "fd_filestat_set_size", "fd_filestat_set_times", "fd_pread",
		"fd_prestat_dir_name", "fd_prestat_get", "fd_pwrite", "fd_read", "fd_readdir", "fd_renumber", "fd_seek", "fd_sync", "fd_tell", "fd_write",
		"path_create_directory", "path_filestat_get", "path_filestat_set_times", "path_open",
		"path_readlink", "path_remove_directory", "path_rename", "path_unlink_file":
		return true
	}
	return false
}

func prepare(ctx context.Context, data []byte) (wazero.Runtime, wazero.CompiledModule, Manifest, error) {
	var m Manifest
	if len(data) > MaxModuleSize {
		return nil, nil, m, fmt.Errorf("WASI_RESOURCE_LIMIT: maximum module size is %d bytes", MaxModuleSize)
	}
	var shared ThreadRequirements
	if err := checkSections(data, &shared); err != nil {
		return nil, nil, m, err
	}
	cfg := wazero.NewRuntimeConfigInterpreter()
	if shared.Maximum != 0 {
		// Inspection and validation never need to map executable memory.
		cfg = cfg.WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesThreads)
	}
	rt := wazero.NewRuntimeWithConfig(ctx, cfg.WithMemoryLimitPages(maxMemoryPages).WithCloseOnContextDone(true))
	ok := false
	defer func() {
		if !ok {
			_ = rt.Close(context.Background())
		}
	}()
	mod, err := rt.CompileModule(ctx, data)
	if err != nil {
		return nil, nil, m, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	if (shared.Maximum != 0) != (len(mod.ImportedMemories()) == 1) {
		return nil, nil, m, fmt.Errorf("WASI_IMPORT_DENIED: imported memory")
	}
	entry := mod.ExportedFunctions()["_start"]
	if entry == nil || len(entry.ParamTypes()) != 0 || len(entry.ResultTypes()) != 0 {
		return nil, nil, m, fmt.Errorf("WASI_MODULE_INVALID: expected _start() without results")
	}
	if _, _, imported := entry.Import(); imported {
		return nil, nil, m, fmt.Errorf("WASI_MODULE_INVALID: imported entry")
	}
	m = Manifest{Format: 1, Target: Target, ABI: ABI, Entry: "_start", SHA256: digest(data), Imports: []string{}}
	if shared.Maximum != 0 {
		m.Target, m.Threads = ThreadsTarget, &shared
		m.Imports = append(m.Imports, "env.memory")
		if worker := mod.ExportedFunctions()[threadEntry]; worker != nil {
			_, _, imported := worker.Import()
			if imported || !slices.Equal(worker.ParamTypes(), []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}) || len(worker.ResultTypes()) != 0 {
				return nil, nil, m, fmt.Errorf("WASI_MODULE_INVALID: expected wasi_thread_start(i32, i32) without results")
			}
			shared.Entry = threadEntry
		}
	}
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		return nil, nil, m, fmt.Errorf("WASI_EXEC_FAILED: %w", err)
	}
	defs := rt.Module(ABI).ExportedFunctionDefinitions()
	for _, fn := range mod.ImportedFunctions() {
		ns, name, valid := fn.Import()
		if valid && ns == "wasi" && name == threadSpawn && m.Threads != nil {
			i32 := []api.ValueType{api.ValueTypeI32}
			if !slices.Equal(fn.ParamTypes(), i32) || !slices.Equal(fn.ResultTypes(), i32) || shared.Entry == "" {
				return nil, nil, m, fmt.Errorf("WASI_MODULE_INVALID: wasi.thread-spawn(i32) -> i32 requires wasi_thread_start(i32, i32)")
			}
			m.Imports = append(m.Imports, ns+"."+name)
			continue
		}
		def := defs[name]
		if !valid || ns != ABI || !permitted(name) || def == nil {
			return nil, nil, m, fmt.Errorf("WASI_IMPORT_DENIED: %s.%s", ns, name)
		}
		if !slices.Equal(def.ParamTypes(), fn.ParamTypes()) || !slices.Equal(def.ResultTypes(), fn.ResultTypes()) {
			return nil, nil, m, fmt.Errorf("WASI_MODULE_INVALID: incorrect signature for %s.%s", ns, name)
		}
		m.Imports = append(m.Imports, name)
	}
	slices.Sort(m.Imports)
	ok = true
	return rt, mod, m, nil
}

// Describe validates a module without executing a start function or giving it
// any access to the host. Bundles pin the import list as well as the bytes.
func Describe(ctx context.Context, file string) (Manifest, error) {
	data, err := readFile(file, MaxModuleSize)
	if err != nil {
		return Manifest{}, err
	}
	return DescribeBytes(ctx, data)
}

func DescribeBytes(ctx context.Context, data []byte) (Manifest, error) {
	rt, _, manifest, err := prepare(ctx, data)
	if err != nil {
		return Manifest{}, err
	}
	return manifest, rt.Close(context.Background())
}

// Inspect reports the validated descriptor when one is provided. Bare
// modules have no declared permissions or provenance.
func Inspect(ctx context.Context, file string) (Manifest, error) {
	data, descriptor, err := readModule(file)
	if err != nil {
		return Manifest{}, err
	}
	actual, err := DescribeBytes(ctx, data)
	if err != nil || descriptor == nil {
		return actual, err
	}
	if err := verifyImports(descriptor, actual); err != nil {
		return Manifest{}, err
	}
	return *descriptor, nil
}

func verifyImports(descriptor *Manifest, actual Manifest) error {
	if descriptor != nil && (descriptor.Target != actual.Target || (descriptor.Threads == nil) != (actual.Threads == nil) ||
		descriptor.Threads != nil && *descriptor.Threads != *actual.Threads) {
		return fmt.Errorf("INTEGRITY_FAILURE: WASI target or thread requirements differ from descriptor")
	}
	if descriptor != nil && !slices.Equal(descriptor.Imports, actual.Imports) {
		return fmt.Errorf("INTEGRITY_FAILURE: WASI import list differs from descriptor")
	}
	return nil
}

func Run(ctx context.Context, file string, opt Options) error {
	_, err := RunTarget(ctx, file, opt)
	return err
}

// RunTarget also reports the actual target of an application invoked by path.
func RunTarget(ctx context.Context, file string, opt Options) (string, error) {
	target := Target
	if opt.Timeout == 0 {
		opt.Timeout = 30 * time.Second
	}
	if opt.Timeout < 0 || opt.Timeout > time.Hour {
		return target, fmt.Errorf("USAGE: WASI timeout must be positive and at most 1h")
	}
	if opt.MaxThreads == 0 {
		opt.MaxThreads = DefaultThreads
	}
	if opt.MaxThreads < 1 || opt.MaxThreads > MaxThreads {
		return target, fmt.Errorf("USAGE: max-threads must be between 1 and %d", MaxThreads)
	}
	ctx, cancel := context.WithTimeout(ctx, opt.Timeout)
	defer cancel()
	data, manifest, err := readModule(file)
	if err != nil {
		return target, err
	}
	if manifest != nil {
		target = manifest.Target
	} else if opt.RequireManifest {
		return target, fmt.Errorf("INTEGRITY_FAILURE: missing required WASI descriptor")
	}
	a, err := authorize(manifest, opt.Grants, opt.PolicyFile)
	if err != nil {
		return target, err
	}
	defer a.close()
	rt, mod, actual, err := prepare(ctx, data)
	if err != nil {
		return target, err
	}
	defer rt.Close(context.Background())
	if err := verifyImports(manifest, actual); err != nil {
		return actual.Target, err
	}
	if a.maxThreads > 0 {
		opt.MaxThreads = min(opt.MaxThreads, a.maxThreads)
	}
	err = execute(ctx, rt, mod, file, data, actual, opt, &a)
	return actual.Target, err
}

func execute(parent context.Context, rt wazero.Runtime, mod wazero.CompiledModule, file string, data []byte, actual Manifest, opt Options, a *access) error {
	// Use one cancellation signal for all Wasm calls and all host I/O. A
	// worker's exit must also interrupt a sibling suspended in stdin or sleep.
	ctx, stop := context.WithCancelCause(parent)
	defer stop(nil)
	argv := append([]string{filepath.Base(file)}, opt.Args...)
	size := 0
	for _, arg := range argv {
		size += len(arg) + 1
		if strings.ContainsRune(arg, 0) || size > 128<<10 || len(argv) > 1024 {
			return fmt.Errorf("WASI_RESOURCE_LIMIT: invalid or excessive arguments")
		}
	}
	var group *threadGroup
	var files *processFiles
	if actual.Threads != nil {
		group = newThreadGroup(ctx, stop, opt.MaxThreads)
		files = &group.files
	}
	budget := &outputBudget{ctx: ctx, files: files, left: 16 << 20, cancel: func() { stop(nil) }}
	config := wazero.NewModuleConfig().WithArgs(argv...).WithName("").
		WithRandSource(rand.Reader).WithSysNanotime().WithSysWalltime().WithNanosleep(func(ns int64) {
		if ns <= 0 {
			return
		}
		defer files.pause()()
		timer := time.NewTimer(time.Duration(ns))
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	})
	if opt.Stdin != nil {
		config = config.WithStdin(cancelReader{ctx: ctx, in: opt.Stdin, files: files})
	}
	if opt.Stdout != nil {
		config = config.WithStdout(limitedOutput{budget, opt.Stdout})
	}
	if opt.Stderr != nil {
		config = config.WithStderr(limitedOutput{budget, opt.Stderr})
	}
	config, err := a.configure(config)
	if err != nil {
		return err
	}
	if group != nil {
		err = group.run(rt.Module(ABI), config, data, *actual.Threads, uint32(len(mod.ImportedFunctions())))
	} else {
		_, err = rt.InstantiateModule(ctx, mod, config)
	}
	if budget.err != nil {
		return budget.err
	}
	if parent.Err() != nil {
		return fmt.Errorf("WASI_RESOURCE_LIMIT: %w (timeout %s)", parent.Err(), opt.Timeout)
	}
	if err == nil {
		return nil
	}
	var exit *sys.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() == 0 {
			return nil
		}
		return &ExitError{Code: exit.ExitCode()}
	}
	if strings.HasPrefix(err.Error(), "WASI_") || strings.HasPrefix(err.Error(), "TARGET_UNSUPPORTED:") {
		return err
	}
	return fmt.Errorf("WASI_EXEC_FAILED: %w", err)
}

type outputBudget struct {
	files  *processFiles
	mu     sync.Mutex
	ctx    context.Context
	left   int
	cancel context.CancelFunc
	err    error
}
type limitedOutput struct {
	budget *outputBudget
	out    io.Writer
}

func (w limitedOutput) Write(p []byte) (int, error) {
	defer w.budget.files.pause()()
	w.budget.mu.Lock()
	defer w.budget.mu.Unlock()
	if len(p) > w.budget.left {
		w.budget.err = fmt.Errorf("WASI_RESOURCE_LIMIT: combined output exceeds 16 MiB")
		w.budget.cancel()
		return 0, w.budget.err
	}
	w.budget.left -= len(p)
	n, err := writeOutput(w.budget.ctx, w.out, p)
	if err != nil {
		if w.budget.ctx.Err() == nil {
			w.budget.err = fmt.Errorf("WASI_EXEC_FAILED: %w", err)
		}
		w.budget.cancel()
	}
	return n, err
}

// An undrained pipe must not suspend a command beyond its deadline. The
// write can outlive a canceled call, so it must own its copy of guest bytes.
func writeOutput(ctx context.Context, w io.Writer, p []byte) (int, error) {
	f, ok := w.(*os.File)
	if !ok {
		return w.Write(p)
	}
	if st, err := f.Stat(); err == nil && st.Mode().IsRegular() {
		return w.Write(p)
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	data := slices.Clone(p)
	go func() { n, err := w.Write(data); done <- result{n, err} }()
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case v := <-done:
		return v.n, v.err
	}
}

// Do not lend a guest-memory slice to a blocking host read. Canceling the
// command must be possible even with an open pipe and no bytes available.
type cancelReader struct {
	files *processFiles
	ctx   context.Context
	in    io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	defer r.files.pause()()
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if f, ok := r.in.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
			return f.Read(p)
		}
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	buf := make([]byte, min(len(p), 64<<10))
	go func() { n, err := r.in.Read(buf); done <- result{n, err} }()
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case v := <-done:
		copy(p, buf[:v.n])
		return v.n, v.err
	}
}
