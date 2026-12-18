package wasirun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

// waitRegistry 记录各实例执行原子等待时的地址。
// wazero 的 wait32 和 wait64 在上下文取消后仍可能永久阻塞，
// 退出时需在同一块共享内存上执行 notify。正常执行时不轮询，也不缩短应用设置的超时。
type waitRegistry struct {
	mu       sync.Mutex
	sleeping map[api.Module]uint32
}

// waitSite 用指令种类和静态偏移量标识可共用一个包装函数的等待点，动态基址仍由调用方传入。
type waitSite struct {
	kind   byte
	offset uint32
}

// waitListener 只监听包装函数，将每次调用的动态参数与该函数对应的偏移量组合成等待地址。
type waitListener struct {
	registry *waitRegistry
	offset   uint32
}

// Before 在进入原子等待前登记当前实例和有效地址，使取消处理能够定位阻塞线程。
func (l waitListener) Before(ctx context.Context, m api.Module, _ api.FunctionDefinition, args []uint64, _ experimental.StackIterator) {
	r := l.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sleeping[m] = uint32(args[0]) + l.offset
}

// After 在等待正常返回后移除登记，避免退出时再次通知已结束的等待。
func (l waitListener) After(_ context.Context, m api.Module, _ api.FunctionDefinition, _ []uint64) {
	l.remove(m)
}

// Abort 在包装函数异常中止时也清理登记，保持与正常返回相同的生命周期。
func (l waitListener) Abort(_ context.Context, m api.Module, _ api.FunctionDefinition, _ error) {
	l.remove(m)
}

// remove 在与唤醒遍历共用的锁内删除当前实例的记录。
func (l waitListener) remove(m api.Module) {
	r := l.registry
	r.mu.Lock()
	delete(r.sleeping, m)
	r.mu.Unlock()
}

// wake 在取消后反复通知已登记且对齐、位于内存范围内的地址，
// 直到线程组确认全部执行实例已返回。
func (r *waitRegistry) wake(memory api.Module, done <-chan struct{}) {
	notify := memory.ExportedFunction("notify")
	// 监听器可能先登记，随后引擎才把线程加入等待队列。
	// 重复通知可以覆盖首次通知早于入队的时间窗口。
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		r.mu.Lock()
		for _, addr := range r.sleeping {
			if addr%4 == 0 && addr < memory.Memory().Size() {
				_, _ = notify.Call(context.Background(), uint64(addr))
			}
		}
		r.mu.Unlock()
		select {
		case <-done:
			return
		case <-ticker.C:
		}
	}
}

// compile 在已验证的模块末尾追加私有包装函数并进行编译，保留原有类型、函数和表索引。
// 磁盘文件及描述文件绑定的原始字节都不改动。
func (g *threadGroup) compile(ctx context.Context, data []byte, imported uint32) error {
	modified, first, sites, err := instrumentWaits(data, imported)
	if err != nil {
		return fmt.Errorf("WASI_MODULE_INVALID: atomic wait instrumentation: %w", err)
	}
	if len(sites) == 0 {
		g.mod, err = compileNative(ctx, g.rt, data)
		return err
	}
	g.waits.sleeping = make(map[api.Module]uint32)
	factory := experimental.FunctionListenerFactoryFunc(func(def api.FunctionDefinition) experimental.FunctionListener {
		// 导入函数和原有函数都排在包装函数之前。无符号减法下溢也会落在 sites 范围之外。
		i := def.Index() - first
		if i >= uint32(len(sites)) {
			return nil
		}
		return waitListener{&g.waits, sites[i].offset}
	})
	ctx = experimental.WithFunctionListenerFactory(ctx, factory)
	mod, err := compileNative(ctx, g.rt, modified)
	if errors.Is(err, errCompilerUnavailable) {
		return err
	}
	if err != nil {
		return fmt.Errorf("WASI_MODULE_INVALID: atomic wait wrappers: %w", err)
	}
	g.mod = mod
	return nil
}

// instrumentWaits 将 wait32 和 wait64 改为签名相同的包装函数调用，
// 返回新模块、首个包装函数索引及对应等待点。没有等待指令时返回空结果，
// 调用方直接编译原模块。
func instrumentWaits(data []byte, imports uint32) ([]byte, uint32, []waitSite, error) {
	var vec [11]section
	var count [11]uint32
	for s := section(data[8:]); len(s) > 0; {
		id := s[0]
		s = s[1:]
		p, err := s.block()
		if err != nil {
			return nil, 0, nil, err
		}
		if id == 1 || id == 3 || id == 10 {
			count[id], err = p.number()
			if err != nil {
				return nil, 0, nil, err
			}
			vec[id] = p
		}
	}
	// 函数索引空间先列导入函数，再列模块定义的函数。新增索引从这两部分之后开始。
	first := imports + count[3]
	declarations, code := vec[3], vec[10]
	indices := map[waitSite]uint32{}
	var sites []waitSite
	var bodies []byte
	unchanged := code
	for range count[10] {
		start := code
		body, err := code.block()
		if err != nil {
			return nil, 0, nil, err
		}
		// 没有原子指令前缀的函数体可直接跳过。命中字节也可能只是立即数，
		// 只有按指令解码后才能决定是否替换。
		if bytes.IndexByte(body, 0xfe) < 0 {
			continue
		}
		cursor := body
		groups, err := cursor.number()
		if err != nil {
			return nil, 0, nil, err
		}
		for range groups {
			if _, err = cursor.number(); err != nil {
				return nil, 0, nil, err
			}
			if _, err = cursor.take(1); err != nil {
				return nil, 0, nil, err
			}
		}
		var rewritten []byte
		for len(cursor) > 0 {
			before := cursor
			site, err := cursor.instruction()
			if err != nil {
				return nil, 0, nil, err
			}
			if site.kind == 0 {
				continue
			}
			// 相同种类和偏移量复用包装函数，限制不同组合总数，避免改写后的模块过度膨胀。
			index, ok := indices[site]
			if !ok {
				if len(sites) >= 4096 {
					return nil, 0, nil, fmt.Errorf("too many distinct wait offsets")
				}
				index = first + uint32(len(sites))
				indices[site] = index
				sites = append(sites, site)
			}
			rewritten = append(rewritten, body[:len(body)-len(before)]...)
			rewritten = binary.AppendUvarint(append(rewritten, 0x10), uint64(index))
			body = cursor
		}
		if rewritten == nil {
			continue
		}
		if bodies == nil {
			bodies = make([]byte, 0, len(vec[10])+128)
		}
		// 未修改的完整函数体连续复制。只为发生替换的函数体重新编码长度。
		bodies = append(bodies, unchanged[:len(unchanged)-len(start)]...)
		bodies = appendBlock(bodies, append(rewritten, body...))
		unchanged = code
	}
	if len(sites) == 0 {
		return nil, 0, nil, nil
	}
	bodies = append(bodies, unchanged...)
	// 为预期值为 i32 或 i64 的两类等待各追加一个函数类型，
	// 地址为 i32、超时为 i64、结果为 i32。限制切片容量以免 append 覆盖原始模块。
	vec[1] = append(vec[1][:len(vec[1]):len(vec[1])], 0x60, 3, 0x7f, 0x7f, 0x7e, 1, 0x7f, 0x60, 3, 0x7f, 0x7e, 0x7e, 1, 0x7f)
	vec[3] = declarations[:len(declarations):len(declarations)]
	for _, site := range sites {
		vec[3] = binary.AppendUvarint(vec[3], uint64(count[1])+uint64(site.kind-1))
		fn := []byte{0, 0x20, 0, 0x20, 1, 0x20, 2, 0xfe, site.kind, site.kind + 1}
		fn = binary.AppendUvarint(fn, uint64(site.offset))
		bodies = appendBlock(bodies, append(fn, 0x0b))
	}
	count[1] += 2
	count[3] += uint32(len(sites))
	count[10] += uint32(len(sites))
	vec[10] = bodies
	out := make([]byte, 0, len(data)+len(sites)*24+32)
	out = append(out, data[:8]...)
	// 按原顺序重建各节。只有类型节、函数节和代码节需要同时更新元素个数和负载长度。
	for s := section(data[8:]); len(s) > 0; {
		id := s[0]
		s = s[1:]
		payload, err := s.block()
		if err != nil {
			return nil, 0, nil, err
		}
		if id == 1 || id == 3 || id == 10 {
			var tmp [binary.MaxVarintLen32]byte
			n := binary.PutUvarint(tmp[:], uint64(count[id]))
			out = binary.AppendUvarint(append(out, id), uint64(n+len(vec[id])))
			out = append(out, tmp[:n]...)
			out = append(out, vec[id]...)
			continue
		}
		out = appendBlock(append(out, id), payload)
	}
	return out, first, sites, nil
}
