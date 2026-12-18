package wasirun

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
)

// outputBudget 在标准输出和标准错误之间共享剩余字节数与错误状态。互斥锁覆盖实际写入，
// 保证两个流一起受限。
type outputBudget struct {
	files  *processFiles
	mu     sync.Mutex
	ctx    context.Context
	left   int
	cancel context.CancelFunc
	err    error
}

// limitedOutput 把单个输出目标与整次执行的配额关联起来。
type limitedOutput struct {
	budget *outputBudget
	out    io.Writer
}

// Write 先预扣整次请求的字节数，超额时整块拒绝并取消程序。
// 底层写入失败时保留已写入数量和实际错误。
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
	n, err := w.out.Write(p)
	if err != nil {
		if w.budget.ctx.Err() == nil {
			w.budget.err = fmt.Errorf("WASI_EXEC_FAILED: %w", err)
		}
		w.budget.cancel()
	}
	return n, err
}

// ioResult 将同一次宿主读写的字节数和错误一起交还调用方，保留部分成功的结果。
type ioResult struct {
	n   int
	err error
}

// streamPump 每个流最多使用一个工作协程和一块独立缓冲区。阻塞调用可能在取消后才结束，
// 正常写入必须等到真实结果返回，以保持顺序并如实报告短写。
type streamPump struct {
	request chan []byte
	result  chan ioResult
	buf     []byte
}

// start 启动串行处理请求的协程。结果通道保留一个槽位，即使调用方已因取消返回，
// 当前操作也能送出结果后退出。
func (s *streamPump) start(ctx context.Context, op func([]byte) (int, error)) {
	s.request, s.result = make(chan []byte), make(chan ioResult, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-s.request:
				n, err := op(b)
				s.result <- ioResult{n, err}
			}
		}
	}()
}

// transfer 允许等待请求或结果时响应取消。写入前复制应用数据，读取完成后才回填，
// 避免取消后宿主仍在访问应用内存。
func (s *streamPump) transfer(ctx context.Context, p []byte, read bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	size := len(p)
	if read {
		size = min(size, 64<<10)
	}
	if cap(s.buf) < size {
		s.buf = make([]byte, size)
	}
	buf := s.buf[:size]
	if !read {
		copy(buf, p)
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case s.request <- buf:
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case v := <-s.result:
		if read {
			copy(p, buf[:v.n])
		}
		return v.n, v.err
	}
}

// regularFile 仅在能确认文件为常规文件时允许直接读写，
// 无法取得元数据时保留可取消的等待路径。
func regularFile(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode().IsRegular()
}

// pipeOutput 为可能阻塞的输出端维护独立的传输协程，首次写入时才启动。
type pipeOutput struct {
	ctx  context.Context
	out  io.Writer
	pump streamPump
}

// commandOutput 为非常规文件和 io.PipeWriter 包装可取消的输出。
// 常规文件及其他自定义写入器沿用调用方的实现。
func commandOutput(ctx context.Context, w io.Writer) io.Writer {
	switch f := w.(type) {
	case *os.File:
		if regularFile(f) {
			return w
		}
	case *io.PipeWriter:
	default:
		return w
	}
	return &pipeOutput{ctx: ctx, out: w}
}

// Write 在首次写入时初始化传输通道。两个输出流已由 outputBudget.mu 串行化，无需再次加锁。
func (w *pipeOutput) Write(p []byte) (int, error) {
	if w.pump.request == nil {
		w.pump.start(w.ctx, w.out.Write)
	}
	return w.pump.transfer(w.ctx, p, false)
}

// cancelReader 对同一标准输入的并发读取排队，并在首次使用时决定能否直接读取常规文件。
type cancelReader struct {
	files  *processFiles
	ctx    context.Context
	in     io.Reader
	mu     sync.Mutex
	pump   streamPump
	direct bool
}

// Read 等待输入期间暂时让出共享文件操作权。管道等输入通过传输协程读取，
// 取消时无需等待底层系统调用结束。
func (r *cancelReader) Read(p []byte) (int, error) {
	defer r.files.pause()()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if !r.direct && r.pump.request == nil {
		f, ok := r.in.(*os.File)
		r.direct = ok && regularFile(f)
		if !r.direct {
			r.pump.start(r.ctx, r.in.Read)
		}
	}
	if r.direct {
		return r.in.Read(p)
	}
	return r.pump.transfer(r.ctx, p, true)
}
