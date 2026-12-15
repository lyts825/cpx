package wasirun

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
)

type outputBudget struct {
	files  *processFiles
	mu     sync.Mutex
	ctx    context.Context
	left   int
	cancel context.CancelFunc
	err    error
}
type limitedOutput struct {
	budget *outputBudget
	out    io.Writer
}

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

type ioResult struct {
	n   int
	err error
}

// A blocking syscall may outlive cancellation. Each stream owns its scratch
// space and at most one worker. The caller always waits for the actual result,
// so writes keep their order and a short write is never acknowledged early.
type streamPump struct {
	request chan []byte
	result  chan ioResult
	buf     []byte
}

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

func regularFile(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode().IsRegular()
}

type pipeOutput struct {
	ctx  context.Context
	out  io.Writer
	pump streamPump
}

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

// Both output streams are serialized by outputBudget.mu.
func (w *pipeOutput) Write(p []byte) (int, error) {
	if w.pump.request == nil {
		w.pump.start(w.ctx, w.out.Write)
	}
	return w.pump.transfer(w.ctx, p, false)
}

type cancelReader struct {
	files  *processFiles
	ctx    context.Context
	in     io.Reader
	mu     sync.Mutex
	pump   streamPump
	direct bool
}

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
