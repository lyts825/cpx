// Package wasigen runs WebAssembly generators in a deterministic WASI environment.
package wasigen

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	wazerosys "github.com/tetratelabs/wazero/sys"
)

// PolicyVersion belongs in every WASI generation action key.
const PolicyVersion = "cpx-wasi-preview1-v2/wazero-" + RuntimeVersion

// Keep the deterministic byte stream stable for existing generators.
const randomDomain = "cpx-wasi-preview1-v1/wazero-" + RuntimeVersion

const (
	generatorFuel    = 10_000_000
	maxArgumentBytes = 64 << 10
	maxArguments     = 256
	maxLogBytes      = 1 << 20
)

// Run executes only the metered form of a validated WASI command. Input and
// output names are relative to /in and /out, respectively. The caller owns
// publication and should publish the returned files as a single action.
func Run(ctx context.Context, module []byte, args []string, inputs map[string][]byte, outputs []string) (map[string][]byte, error) {
	return runWithFuel(ctx, module, args, inputs, outputs, generatorFuel)
}

func runWithFuel(ctx context.Context, module []byte, args []string, inputs map[string][]byte, outputs []string, fuel uint64) (map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(module) == 0 || len(module) > meterInputBytes {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: invalid generator module size")
	}
	module = slices.Clone(module)
	command, err := generatorArguments(args)
	if err != nil {
		return nil, err
	}
	quota := new(runQuota)
	in, out, err := newGeneratorFS(inputs, outputs, quota)
	if err != nil {
		return nil, err
	}
	if err := validateMeterInput(module); err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	config := wazero.NewRuntimeConfigInterpreter().
		WithCoreFeatures(api.CoreFeaturesV2.SetEnabled(api.CoreFeatureSIMD, false)).
		WithMemoryLimitPages(meterMemoryPages).
		WithCloseOnContextDone(true).
		WithDebugInfoEnabled(false)
	runtime := wazero.NewRuntimeWithConfig(ctx, config)
	defer runtime.Close(context.Background())
	original, err := runtime.CompileModule(ctx, module)
	if err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	err = checkGeneratorModule(original)
	closeErr := original.Close(ctx)
	if err != nil || closeErr != nil {
		return nil, errors.Join(err, closeErr)
	}
	metered, meter, err := instrumentModule(module, fuel)
	if err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	executable, err := runtime.CompileModule(ctx, metered)
	if err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: metered module: %w", err)
	}
	defer executable.Close(context.Background())
	if err := instantiateGeneratorWASI(ctx, runtime, quota); err != nil {
		return nil, err
	}
	mounts := wazero.NewFSConfig().(sysfs.FSConfig).
		WithSysFSMount(in, "/in").(sysfs.FSConfig).
		WithSysFSMount(out, "/out")
	random := rand.NewChaCha8(sha256.Sum256([]byte(randomDomain)))
	guestConfig := wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions().
		WithArgs(command...).
		WithFSConfig(mounts).
		WithWalltime(func() (int64, int32) { return fixedEpoch, 0 }, 1).
		WithNanotime(func() int64 { return 0 }, 1).
		WithRandSource(quotaReader{random, quota}).
		WithStdout(&boundedLog{quota: quota}).
		WithStderr(&boundedLog{quota: quota})
	guest, err := runtime.InstantiateModule(ctx, executable, guestConfig)
	if err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	defer guest.Close(context.Background())
	counter := guest.ExportedGlobal(meter.fuelGlobal)
	if counter == nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: metered generator lacks its instruction counter")
	}
	_, err = guest.ExportedFunction("_start").Call(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if quota.exceeded {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: generator exceeded its I/O budget")
	}
	if err != nil {
		var exit *wazerosys.ExitError
		switch {
		case errors.As(err, &exit) && exit.ExitCode() == 0:
		case counter.Get() == fuelExhaustedValue:
			return nil, fmt.Errorf("WASI_FUEL_EXHAUSTED: generator exceeded %d fuel units", fuel)
		default:
			return nil, fmt.Errorf("WASI_EXEC_FAILED: %w", err)
		}
	}
	return out.collect(outputs)
}

func generatorArguments(args []string) ([]string, error) {
	if len(args) > maxArguments {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: too many generator arguments")
	}
	size := 0
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return nil, fmt.Errorf("WASI_MODULE_INVALID: generator argument includes a NUL byte")
		}
		if len(arg) >= maxArgumentBytes-size {
			return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: generator arguments exceed their byte budget")
		}
		size += len(arg) + 1
	}
	return append([]string{"cpx-generator"}, args...), nil
}

func checkGeneratorModule(module wazero.CompiledModule) error {
	if len(module.ImportedMemories()) != 0 {
		return fmt.Errorf("WASI_IMPORT_DENIED: imported memory is forbidden")
	}
	for _, fn := range module.ImportedFunctions() {
		namespace, name, _ := fn.Import()
		if namespace != wasi_snapshot_preview1.ModuleName || !permittedWASIFunction(name) {
			return fmt.Errorf("WASI_IMPORT_DENIED: %s.%s", namespace, name)
		}
	}
	entry := module.ExportedFunctions()["_start"]
	if entry == nil || len(entry.ParamTypes()) != 0 || len(entry.ResultTypes()) != 0 {
		return fmt.Errorf("WASI_MODULE_INVALID: expected a WASI _start command")
	}
	if _, _, imported := entry.Import(); imported {
		return fmt.Errorf("WASI_MODULE_INVALID: _start must be defined by the metered module")
	}
	return nil
}

func permittedWASIFunction(name string) bool {
	switch name {
	case "args_get", "args_sizes_get", "environ_get", "environ_sizes_get",
		"clock_res_get", "clock_time_get", "random_get", "proc_exit", "poll_oneoff",
		"fd_advise", "fd_close", "fd_datasync", "fd_fdstat_get", "fd_fdstat_set_flags",
		"fd_fdstat_set_rights", "fd_filestat_get", "fd_filestat_set_size", "fd_pread",
		"fd_prestat_dir_name", "fd_prestat_get", "fd_pwrite", "fd_read",
		"fd_readdir", "fd_seek", "fd_sync", "fd_tell", "fd_write",
		"path_create_directory", "path_filestat_get", "path_open":
		return true
	default:
		return false
	}
}
