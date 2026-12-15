// Package timings records optional cumulative work for a single invocation.
// Independent actions may overlap, so the phase times do not sum to wall time.
package timings

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

type Phase int

const (
	Resolve Phase = iota
	Toolchain
	Sandbox
	Scan
	Compile
	Link
	CacheRead
	CacheWrite
	IDE
	count
)

var labels = [count]struct{ key, name string }{
	Resolve:    {"resolve", "依赖解析"},
	Toolchain:  {"toolchain", "工具链加载与校验"},
	Sandbox:    {"sandbox", "沙箱准备"},
	Scan:       {"scan", "头文件依赖扫描"},
	Compile:    {"compile", "编译"},
	Link:       {"link", "链接与归档"},
	CacheRead:  {"cache_read", "缓存读取与复核"},
	CacheWrite: {"cache_write", "缓存写入"},
	IDE:        {"ide", "IDE 配置更新"},
}

type recorder struct {
	started time.Time
	ns      [count]atomic.Int64
}

type key struct{}
type commandKey struct{}

func Enable(ctx context.Context) context.Context {
	return context.WithValue(ctx, key{}, &recorder{started: time.Now()})
}

func get(ctx context.Context) *recorder {
	r, _ := ctx.Value(key{}).(*recorder)
	return r
}

func noop() {}

// Start returns a completion function to invoke once. Sandbox preparation is
// charged separately from the command which requested it.
func Start(ctx context.Context, p Phase) func() {
	r := get(ctx)
	if r == nil {
		return noop
	}
	started := time.Now()
	return func() {
		d := int64(time.Since(started))
		r.ns[p].Add(d)
		if p == Sandbox {
			if parent, ok := ctx.Value(commandKey{}).(Phase); ok {
				r.ns[parent].Add(-d)
			}
		}
	}
}

func Command(ctx context.Context, phase Phase, run func(context.Context) error) error {
	if get(ctx) == nil {
		return run(ctx)
	}
	defer Start(ctx, phase)()
	return run(context.WithValue(ctx, commandKey{}, phase))
}

func Milliseconds(ctx context.Context) map[string]float64 {
	r := get(ctx)
	if r == nil {
		return nil
	}
	ms := map[string]float64{"total": float64(time.Since(r.started).Microseconds()) / 1000}
	for i, label := range labels {
		ms[label.key] = float64(r.ns[i].Load()/1000) / 1000
	}
	return ms
}

func Print(ctx context.Context, out io.Writer) {
	ms := Milliseconds(ctx)
	if ms == nil {
		return
	}
	fmt.Fprintf(out, "构建总耗时 %.2f ms（各阶段为累计耗时，并行动作可重叠）\n", ms["total"])
	for _, label := range labels {
		fmt.Fprintf(out, "  %s  %.2f ms\n", label.name, ms[label.key])
	}
}
