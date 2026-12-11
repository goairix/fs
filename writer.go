package fs

import (
	"context"
	"io"
	"sync"
)

type pipeWriter struct {
	ctx       context.Context
	pw        *io.PipeWriter
	done      chan error
	closeOnce sync.Once
	closeErr  error
}

// OpenWriter 基于 io.Pipe 返回一个流式 io.WriteCloser，后台调用 fsys.Put，
// 避免在内存中全量缓冲整个对象。Close 是幂等的，并会等待 Put 完成并返回其错误。
func OpenWriter(ctx context.Context, fsys FS, p string, opts ...PutOption) io.WriteCloser {
	if ctx == nil {
		ctx = context.Background()
	}
	pr, pw := io.Pipe()
	w := &pipeWriter{
		ctx:  ctx,
		pw:   pw,
		done: make(chan error, 1),
	}

	stopCancel := context.AfterFunc(ctx, func() {
		err := ctx.Err()
		_ = pw.CloseWithError(err)
		_ = pr.CloseWithError(err)
	})

	go func() {
		defer stopCancel()
		err := fsys.Put(ctx, p, pr, opts...)
		if err != nil {
			_ = pr.CloseWithError(err)
		} else {
			_ = pr.Close()
		}
		w.done <- err
	}()

	return w
}

func (w *pipeWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.pw.Write(p)
}

func (w *pipeWriter) Close() error {
	w.closeOnce.Do(func() {
		_ = w.pw.Close()
		w.closeErr = <-w.done
	})
	return w.closeErr
}
