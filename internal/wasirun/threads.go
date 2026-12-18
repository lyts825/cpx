package wasirun

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/sys"
)

// 线程限额包括主线程。启动入口与宿主导入名称由 WASI 线程接口约定，
// 供模块校验和实际启动共用。
const (
	DefaultThreads = 16 // 包含主线程在内的活跃实例总数
	MaxThreads     = 64
	threadEntry    = "wasi_thread_start"
	threadSpawn    = "thread-spawn"
)

// threadGroup 管理一次应用执行的全部线程。
// 每个实例有独立的全局变量、栈、线程局部存储初始化和函数句柄，
// 只有线性内存和包含文件描述符的 WASI 进程上下文由各线程共享。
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

// newThreadGroup 为主线程预留一个名额，剩余容量控制可同时运行的工作实例数。
func newThreadGroup(ctx context.Context, stop context.CancelCauseFunc, limit int) *threadGroup {
	return &threadGroup{ctx: ctx, stop: stop, slots: make(chan struct{}, limit-1)}
}

// run 编译应用并建立共享内存、宿主调用和取消时的唤醒机制。
// 主线程退出后等待所有工作实例及唤醒协程结束，再释放运行时。
func (g *threadGroup) run(p *program, config wazero.ModuleConfig, data []byte, plan executionPlan) error {
	ctx := g.ctx
	// 即使只允许一个实例，共享内存也需要编译引擎提供的机器内存模型。
	rt, err := compilerRuntime(ctx, true)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background())
	g.rt = rt
	// 主线程使用编号 1。应用看到的线程号必须为正且小于 2 的 29 次方，与宿主线程号无关。
	g.next.Store(1)
	if err := g.compile(plan.compileContext(ctx), data, p.shape.functionImports); err != nil {
		return err
	}
	// 共享内存模块要存活到全部线程退出，尤其要保证应用取消后仍可调用其中的 notify。
	req := p.manifest.Threads
	env, err := rt.InstantiateWithConfig(ctx, sharedModule(req.Minimum, req.Maximum), config.WithName("env").WithStartFunctions())
	if err != nil {
		return err
	}
	if err := g.installImports(env, p.rt.Module(ABI)); err != nil {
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
	// 保留最先触发取消的原因。所有工作线程返回后才停止唤醒循环，避免遗留阻塞的原子等待。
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

// invoke 每次调用创建一个匿名实例，显式运行所选入口，结束时只关闭当前实例。
func (g *threadGroup) invoke(entry string, args ...uint64) error {
	if err := g.ctx.Err(); err != nil {
		return err
	}
	// 保留编译器生成的模块初始化逻辑，禁用默认的 _start 自动调用。
	// 工作线程再创建子线程时也不能重复执行主入口。
	instance, err := g.rt.InstantiateModule(g.ctx, g.mod, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		return err
	}
	defer instance.Close(context.Background())
	_, err = instance.ExportedFunction(entry).Call(g.ctx, args...)
	return err
}

// reserve 优先立即取得名额。所有名额都占用时，只为即将退出的实例短暂等待。
func (g *threadGroup) reserve() bool {
	if cap(g.slots) == 0 {
		return false
	}
	select {
	case g.slots <- struct{}{}:
		return true
	default:
	}
	// libc 在工作线程返回前就会唤醒 pthread_join，给该实例时间完成收尾并归还名额。
	// 等待必须有界，因为占用名额的线程本身也可能正在申请子线程。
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

// spawn 分配应用线程号并异步调用线程入口。启动前的失败由当前函数归还名额，
// 启动后由工作协程在退出时归还。
func (g *threadGroup) spawn(arg uint32) uint32 {
	const failed = ^uint32(0)
	if g.ctx.Err() != nil {
		return failed
	}
	if !g.reserve() {
		// WASI 用负值表示创建失败，使 pthread_create 可以返回 EAGAIN，让应用自行处理资源不足。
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

// installImports 通过共享内存模块转发 WASI 调用，让所有实例使用同一张进程文件表。
// 默认实现为每个实例维护独立描述符，不能并发修改同一张表。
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
			// proc_exit 结束整个进程。先记录退出状态并取消同组线程，再中断当前调用。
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

// processFiles 分开保护共享描述符表和文件偏移量。先取得描述符锁再锁表，
// 这样阻塞读取时能保留当前描述符，同时允许其他线程打开不同文件。
type processFiles struct {
	table       sync.RWMutex
	descriptors [3 + 64]sync.Mutex
}

// stripe 为三个标准流各保留一把锁。其余描述符映射到固定数量的锁，
// 避免锁数量随应用传入的编号增长。
func (f *processFiles) stripe(fd uint32) uint32 {
	if fd < 3 {
		return fd
	}
	return 3 + (fd-3)%uint32(len(f.descriptors)-3)
}

// acquire 按 WASI 操作选用表读锁或写锁。返回的函数按相反顺序释放本次调用持有的所有锁。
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
	// 重编号会同时修改两个描述符。按锁编号递增获取，同一把锁只取一次，
	// 避免交叉重编号时相互等待。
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

// pause fd_read、fd_write 和 poll_oneoff 在解析描述符后才调用标准流或时钟回调。
// 回调阻塞前暂时释放表读锁，返回 WASI 前恢复。单线程模式没有共享表。
func (f *processFiles) pause() func() {
	if f == nil {
		return func() {}
	}
	f.table.RUnlock()
	return f.table.RLock
}

// appendBlock 先写无符号变长编码的字节长度，再追加原始内容，可用于编码节和函数体。
func appendBlock(out []byte, contents []byte) []byte {
	return append(binary.AppendUvarint(out, uint64(len(contents))), contents...)
}

// sharedModule 生成导出共享内存和 notify 的最小模块。初始值和上限都要与声明匹配，
// 若起始页数超出链接时的堆边界，wasi-libc 可能漏算多出的页，导致线程局部存储分配失败。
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
