package wasigen

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

const (
	maxHostWork      = 1 << 20
	maxHostIOVecs    = 1024
	maxHostBuffer    = maxFileBytes
	maxHostDirBuffer = 1 << 20
	maxHostPath      = 4096
	wasiErrnoTooBig  = 1
	wasiErrnoFault   = 21
	wasiErrnoIntr    = 27
	wasiErrnoNosys   = 52
)

// instantiateGeneratorWASI publishes only the admitted preview1 functions.
// A wrapper sees the caller and its operands before wazero processes guest
// buffers, including when the call originates in a function table.
func instantiateGeneratorWASI(ctx context.Context, runtime wazero.Runtime, quota *runQuota) error {
	stock := runtime.NewHostModuleBuilder("cpx-wasi-preview1-template")
	wasi_snapshot_preview1.NewFunctionExporter().ExportFunctions(stock)
	compiled, err := stock.Compile(ctx)
	if err != nil {
		return err
	}
	defer compiled.Close(context.Background())

	host := runtime.NewHostModuleBuilder(wasi_snapshot_preview1.ModuleName)
	exports := compiled.ExportedFunctions()
	for _, name := range slices.Sorted(maps.Keys(exports)) {
		if !permittedWASIFunction(name) {
			continue
		}
		def := exports[name]
		implementation, ok := def.GoFunction().(api.GoModuleFunction)
		if !ok {
			return fmt.Errorf("WASI_MODULE_INVALID: unsupported host implementation for %s", name)
		}
		results := def.ResultTypes()
		wrapper := api.GoModuleFunc(func(ctx context.Context, guest api.Module, stack []uint64) {
			if errno := hostWorkErrno(ctx, quota, guest, name, stack); errno != 0 {
				if len(results) != 0 {
					stack[0] = errno
				}
				return
			}
			// SDK 35 links poll_oneoff from the stdio lock fallback even
			// for single-threaded programs. Accept the import, but never
			// wait on host time or descriptors in a metered generator.
			if name == "poll_oneoff" {
				stack[0] = wasiErrnoNosys
				return
			}
			implementation.Call(ctx, guest, stack)
		})
		host.NewFunctionBuilder().WithGoModuleFunction(wrapper, def.ParamTypes(), results).Export(name)
	}
	_, err = host.Instantiate(ctx)
	return err
}

func hostWorkErrno(ctx context.Context, quota *runQuota, guest api.Module, name string, stack []uint64) uint64 {
	if ctx.Err() != nil {
		return wasiErrnoIntr
	}
	if quota.exceeded {
		return wasiErrnoTooBig
	}
	cost, errno := generatorHostWork(ctx, guest, name, stack)
	if errno == wasiErrnoTooBig || cost > maxHostWork-quota.hostWork {
		quota.exceeded = true
		return wasiErrnoTooBig
	}
	quota.hostWork += cost
	return errno
}

func generatorHostWork(ctx context.Context, guest api.Module, name string, stack []uint64) (uint64, uint64) {
	switch name {
	case "fd_read", "fd_write", "fd_pread", "fd_pwrite":
		return ioVectorWork(ctx, guest.Memory(), uint32(stack[1]), uint32(stack[2]))
	case "fd_readdir":
		cost, errno := hostBufferWork(uint64(uint32(stack[2])), maxHostDirBuffer)
		// A directory walk can consult the virtual inventory even on an
		// empty guest buffer. Bound repeated calls separately from I/O.
		return cost + maxFileCount, errno
	case "fd_prestat_dir_name", "path_create_directory":
		return hostBufferWork(uint64(uint32(stack[2])), maxHostPath)
	case "path_open", "path_filestat_get":
		return hostBufferWork(uint64(uint32(stack[3])), maxHostPath)
	case "random_get":
		return hostBufferWork(uint64(uint32(stack[1])), maxHostBuffer)
	case "fd_filestat_set_size":
		return hostBufferWork(stack[1], maxHostBuffer)
	case "args_get":
		return 1 + maxArguments + (maxArgumentBytes+63)/64, 0
	default:
		return 1, 0
	}
}

func hostBufferWork(size, limit uint64) (uint64, uint64) {
	if size > limit {
		return 0, wasiErrnoTooBig
	}
	return 1 + (size+63)/64, 0
}

func ioVectorWork(ctx context.Context, memory api.Memory, offset, count uint32) (uint64, uint64) {
	if count > maxHostIOVecs {
		return 0, wasiErrnoTooBig
	}
	cost := 1 + uint64(count)
	if memory == nil {
		return cost, wasiErrnoFault
	}
	vectors, ok := memory.Read(offset, count*8)
	if !ok {
		return cost, wasiErrnoFault
	}
	var bytes uint64
	for i := 4; i < len(vectors); i += 8 {
		if ctx.Err() != nil {
			return cost, wasiErrnoIntr
		}
		bytes += uint64(binary.LittleEndian.Uint32(vectors[i : i+4]))
		if bytes > maxHostBuffer {
			return 0, wasiErrnoTooBig
		}
	}
	return cost + (bytes+63)/64, 0
}
