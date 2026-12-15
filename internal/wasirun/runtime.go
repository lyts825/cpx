package wasirun

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
)

type Options struct {
	RequireManifest bool
	Engine          Engine
	CompilerWorkers int
	Prepared        *PreparedModules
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

// Validate the original bytes before choosing an execution engine. Neither
// inspection nor build-time validation needs executable memory.
func prepare(ctx context.Context, data []byte, hash string) (*program, error) {
	var shape moduleShape
	if len(data) > MaxModuleSize {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: maximum module size is %d bytes", MaxModuleSize)
	}
	if err := checkSections(data, &shape); err != nil {
		return nil, err
	}
	shared := shape.shared
	cfg := wazero.NewRuntimeConfigInterpreter()
	if shared.Maximum != 0 {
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
		return nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	if hash == "" {
		hash = digest(data)
	}
	if (shared.Maximum != 0) != (len(mod.ImportedMemories()) == 1) {
		return nil, fmt.Errorf("WASI_IMPORT_DENIED: imported memory")
	}
	entry := mod.ExportedFunctions()["_start"]
	if entry == nil || len(entry.ParamTypes()) != 0 || len(entry.ResultTypes()) != 0 {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: expected _start() without results")
	}
	if _, _, imported := entry.Import(); imported {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: imported entry")
	}
	m := Manifest{Format: 1, Target: Target, ABI: ABI, Entry: "_start", SHA256: hash, Imports: []string{}}
	if shared.Maximum != 0 {
		m.Target, m.Threads = ThreadsTarget, &shared
		m.Imports = append(m.Imports, "env.memory")
		if worker := mod.ExportedFunctions()[threadEntry]; worker != nil {
			_, _, imported := worker.Import()
			if imported || !slices.Equal(worker.ParamTypes(), []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}) || len(worker.ResultTypes()) != 0 {
				return nil, fmt.Errorf("WASI_MODULE_INVALID: expected wasi_thread_start(i32, i32) without results")
			}
			shared.Entry = threadEntry
		}
	}
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		return nil, fmt.Errorf("WASI_EXEC_FAILED: %w", err)
	}
	defs := rt.Module(ABI).ExportedFunctionDefinitions()
	for _, fn := range mod.ImportedFunctions() {
		ns, name, valid := fn.Import()
		if valid && ns == "wasi" && name == threadSpawn && m.Threads != nil {
			i32 := []api.ValueType{api.ValueTypeI32}
			if !slices.Equal(fn.ParamTypes(), i32) || !slices.Equal(fn.ResultTypes(), i32) || shared.Entry == "" {
				return nil, fmt.Errorf("WASI_MODULE_INVALID: wasi.thread-spawn(i32) -> i32 requires wasi_thread_start(i32, i32)")
			}
			m.Imports = append(m.Imports, ns+"."+name)
			continue
		}
		def := defs[name]
		if !valid || ns != ABI || !permitted(name) || def == nil {
			return nil, fmt.Errorf("WASI_IMPORT_DENIED: %s.%s", ns, name)
		}
		if !slices.Equal(def.ParamTypes(), fn.ParamTypes()) || !slices.Equal(def.ResultTypes(), fn.ResultTypes()) {
			return nil, fmt.Errorf("WASI_MODULE_INVALID: incorrect signature for %s.%s", ns, name)
		}
		m.Imports = append(m.Imports, name)
	}
	slices.Sort(m.Imports)
	if m.Threads != nil {
		// The thread group uses only the host WASI exports. Drop the guest's
		// interpreter IR before rewriting waits and allocating native code.
		if err := mod.Close(ctx); err != nil {
			return nil, err
		}
		mod = nil
	}
	ok = true
	return &program{rt: rt, mod: mod, manifest: m, shape: shape}, nil
}

// Describe validates a module without executing a start function or giving it
// any access to the host. Bundles pin the import list as well as the bytes.
func Describe(ctx context.Context, file string) (Manifest, error) {
	return (*PreparedModules)(nil).Describe(ctx, file)
}

func DescribeBytes(ctx context.Context, data []byte) (Manifest, error) {
	return (*PreparedModules)(nil).DescribeBytes(ctx, data)
}

// Inspect reports the validated descriptor when one is provided. Bare
// modules have no declared permissions or provenance.
func Inspect(ctx context.Context, file string) (Manifest, error) {
	data, descriptor, err := readModule(file)
	if err != nil {
		return Manifest{}, err
	}
	if descriptor == nil {
		return DescribeBytes(ctx, data)
	}
	actual, err := (*PreparedModules)(nil).describe(ctx, data, descriptor.SHA256)
	if err != nil {
		return Manifest{}, err
	}
	if err = verifyImports(descriptor, actual); err != nil {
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
	if opt.Engine != "" && !opt.Engine.Valid() {
		return target, fmt.Errorf("USAGE: engine must be auto, interpreter or compiler")
	}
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
	var hash string
	var p *program
	if manifest != nil {
		// readModule verified the digest against the current bytes. A
		// prepared runtime is single-use, never shared across invocations.
		hash = manifest.SHA256
		p = opt.Prepared.take(hash)
	}
	if p == nil {
		p, err = prepare(ctx, data, hash)
		if err != nil {
			return target, err
		}
	}
	defer p.close()
	target = p.manifest.Target
	if err := verifyImports(manifest, p.manifest); err != nil {
		return target, err
	}
	if p.manifest.Threads != nil && opt.Engine == Interpreter {
		return target, fmt.Errorf("TARGET_UNSUPPORTED: WASI threads require the compiler engine")
	}
	if a.maxThreads > 0 {
		opt.MaxThreads = min(opt.MaxThreads, a.maxThreads)
	}
	err = p.execute(ctx, file, data, opt, &a)
	return target, err
}

func (p *program) execute(parent context.Context, file string, data []byte, opt Options, a *access) error {
	if err := parent.Err(); err != nil {
		return fmt.Errorf("WASI_RESOURCE_LIMIT: %w (timeout %s)", err, opt.Timeout)
	}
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
	if p.manifest.Threads != nil {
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
		config = config.WithStdin(&cancelReader{ctx: ctx, in: opt.Stdin, files: files})
	}
	if opt.Stdout != nil {
		config = config.WithStdout(limitedOutput{budget, commandOutput(ctx, opt.Stdout)})
	}
	if opt.Stderr != nil {
		config = config.WithStderr(limitedOutput{budget, commandOutput(ctx, opt.Stderr)})
	}
	config, err := a.configure(config)
	if err != nil {
		return err
	}
	if ctx.Err() == nil {
		plan := p.planExecution(ctx, opt, a)
		if group != nil {
			err = group.run(p, config, data, plan)
		} else {
			err = p.runSingle(ctx, config, data, plan, opt.Engine)
		}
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
