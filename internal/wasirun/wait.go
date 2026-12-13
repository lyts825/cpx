package wasirun

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"time"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

// wazero's memory.atomic.wait32/64 may block forever, even after a context
// is canceled. Observe just those instructions, then use a WebAssembly
// memory.atomic.notify in the same memory to wake sleepers on group exit.
// Normal execution never polls or shortens the application's wait timeouts.
type waitRegistry struct {
	mu       sync.Mutex
	sleeping map[api.Module]uint32
}

type waitSite struct {
	kind   byte
	offset uint32
}

type waitListener struct {
	registry *waitRegistry
	offset   uint32
}

func (l waitListener) Before(ctx context.Context, m api.Module, _ api.FunctionDefinition, args []uint64, _ experimental.StackIterator) {
	r := l.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sleeping[m] = uint32(args[0]) + l.offset
}
func (l waitListener) After(_ context.Context, m api.Module, _ api.FunctionDefinition, _ []uint64) {
	l.remove(m)
}
func (l waitListener) Abort(_ context.Context, m api.Module, _ api.FunctionDefinition, _ error) {
	l.remove(m)
}
func (l waitListener) remove(m api.Module) {
	r := l.registry
	r.mu.Lock()
	delete(r.sleeping, m)
	r.mu.Unlock()
}

func (r *waitRegistry) wake(memory api.Module, done <-chan struct{}) {
	notify := memory.ExportedFunction("notify")
	// A listener may have run just before the engine enqueues its waiter.
	// Keep waking outstanding addresses until all execution agents return.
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

// The original module has already been validated. Append private wrappers,
// keeping every original type, function and table index intact. The binary
// on disk and the bytes bound to its descriptor are never rewritten.
func (g *threadGroup) compile(data []byte, imported uint32) error {
	modified, first, sites, err := instrumentWaits(data, imported)
	if err != nil {
		return fmt.Errorf("WASI_MODULE_INVALID: atomic wait instrumentation: %w", err)
	}
	if len(sites) == 0 {
		g.mod, err = g.rt.CompileModule(g.ctx, data)
		return err
	}
	g.waits.sleeping = make(map[api.Module]uint32)
	factory := experimental.FunctionListenerFactoryFunc(func(def api.FunctionDefinition) experimental.FunctionListener {
		i := def.Index() - first
		if i >= uint32(len(sites)) {
			return nil
		}
		return waitListener{&g.waits, sites[i].offset}
	})
	ctx := experimental.WithFunctionListenerFactory(g.ctx, factory)
	mod, err := g.rt.CompileModule(ctx, modified)
	if err != nil {
		return fmt.Errorf("WASI_MODULE_INVALID: atomic wait wrappers: %w", err)
	}
	g.mod = mod
	return nil
}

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
	first := imports + count[3]
	declarations, code := vec[3], vec[10]
	indices := map[waitSite]uint32{}
	var sites []waitSite
	var bodies []byte
	for range count[10] {
		body, err := code.block()
		if err != nil {
			return nil, 0, nil, err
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
		if rewritten != nil {
			body = append(rewritten, body...)
		}
		bodies = appendBlock(bodies, body)
	}
	if len(sites) == 0 {
		return nil, 0, nil, nil
	}
	// (i32, i32/i64, i64) -> i32, with the original memory offset.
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
	out := append([]byte(nil), data[:8]...)
	for s := section(data[8:]); len(s) > 0; {
		id := s[0]
		s = s[1:]
		payload, err := s.block()
		if err != nil {
			return nil, 0, nil, err
		}
		if id == 1 || id == 3 || id == 10 {
			payload = append(binary.AppendUvarint(nil, uint64(count[id])), vec[id]...)
		}
		out = appendBlock(append(out, id), payload)
	}
	return out, first, sites, nil
}
