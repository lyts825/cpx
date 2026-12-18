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

// 限制一次 WASI 调用传入的向量、缓冲区和路径长度，并为整次执行累计宿主工作量。
// 错误值按 Preview 1 的 errno 返回给模块。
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

// instantiateGeneratorWASI 仅用获准的 Preview 1 函数创建宿主模块。
// 在运行时处理客体缓冲区前检查参数并计量，
// 通过函数表发起的间接调用也会经过同一层检查。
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
			// SDK 35 的标准流锁回退路径即使在单线程下也会引用 poll_oneoff。
			// 允许链接该导入，调用时返回未实现，避免等待宿主时钟或描述符。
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

// hostWorkErrno 将上下文取消、单次超限与累计超限转换成 WASI 错误码，
// 记录超限状态以阻止最终输出被接受。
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

// generatorHostWork 根据各宿主调用的参数位置估算本次处理的字节数或向量数量，
// 未涉及缓冲区的普通调用按固定成本计量。
func generatorHostWork(ctx context.Context, guest api.Module, name string, stack []uint64) (uint64, uint64) {
	switch name {
	case "fd_read", "fd_write", "fd_pread", "fd_pwrite":
		return ioVectorWork(ctx, guest.Memory(), uint32(stack[1]), uint32(stack[2]))
	case "fd_readdir":
		cost, errno := hostBufferWork(uint64(uint32(stack[2])), maxHostDirBuffer)
		// 即使客体提供空缓冲区，读取目录也可能遍历虚拟文件清单，需在字节数之外限制重复调用。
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

// hostBufferWork 先检查单次请求上限，再收取固定调用成本和向上取整的每 64 字节成本。
func hostBufferWork(size, limit uint64) (uint64, uint64) {
	if size > limit {
		return 0, wasiErrnoTooBig
	}
	return 1 + (size+63)/64, 0
}

// ioVectorWork 限制向量数量，再读取客体内存中的 iovec 表。逐项累计长度并检查总量，
// 防止分散请求绕过字节上限。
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
	// 每项是两个小端 32 位整数，第二个才是长度，使用更宽的累加器避免总和回绕。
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
