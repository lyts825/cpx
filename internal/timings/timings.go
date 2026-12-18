// Package timings 按单次命令累计各阶段的工作时间。多个动作可以并行，
// 各阶段之和可能大于从命令开始到结束的实际耗时。
package timings

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// Phase 同时用作计数器和输出标签的下标。增加阶段时要在 count 前声明并补齐 labels。
type Phase int

// 阶段编号直接索引记录数组，末尾的 count 仅表示容量，不能作为可计时的实际阶段。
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

// labels 将稳定的机器字段名与展示名称分开，文本输出按阶段顺序排列。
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

// recorder 由同一次调用的工作协程共享。每个阶段独立累加纳秒数，避免并发更新丢失。
type recorder struct {
	started time.Time
	ns      [count]atomic.Int64
}

// key 标识当前命令的计时器，未启用计时时上下文中没有这个值。
type key struct{}

// commandKey 标记包含沙箱准备工作的外层阶段，供内层计时结束时扣减。
type commandKey struct{}

// Enable 为这次调用建立独立的计时器。后续动作需沿用返回的上下文才能汇总到同一份报告。
func Enable(ctx context.Context) context.Context {
	return context.WithValue(ctx, key{}, &recorder{started: time.Now()})
}

// get 允许调用方省略计时器，未启用时返回 nil。
func get(ctx context.Context) *recorder {
	r, _ := ctx.Value(key{}).(*recorder)
	return r
}

// noop 让未开启计时的调用方也能无条件用 defer 结束计时。
func noop() {}

// Start 从调用时刻开始计时，返回的结束函数应恰好调用一次。
// 沙箱准备单独计时，结束时从外层命令的耗时中扣除同一段时间。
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

// Command 为外部命令记录所属阶段，并向下传递阶段标记。命令失败时仍会累计已用时间。
func Command(ctx context.Context, phase Phase, run func(context.Context) error) error {
	if get(ctx) == nil {
		return run(ctx)
	}
	defer Start(ctx, phase)()
	return run(context.WithValue(ctx, commandKey{}, phase))
}

// Milliseconds 按微秒精度返回毫秒数。total 取实际经过的时间，
// 各阶段独立读取累计值，未启用计时时返回 nil。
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

// Print 按固定顺序输出人可读的计时报告，未启用计时时保持静默。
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
