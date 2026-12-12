package fs

import (
	"io"
	"sync"
)

const defaultProgressStep = 64 << 10 // 64 KiB 字节级回调节流步长

// ProgressFunc 报告流式传输进度；total < 0 表示总长度未知。
// 回调在多并发下保证串行调用且 transferred 单调不减。
type ProgressFunc func(transferred, total int64)

type progressTracker struct {
	mu           sync.Mutex
	fn           ProgressFunc
	total        int64
	transferred  int64
	lastReported int64
	minStep      int64
	reportedOnce bool
}

func newProgressTracker(fn ProgressFunc, total, minStep int64) *progressTracker {
	if fn == nil {
		return nil
	}
	if minStep < 0 {
		minStep = 0
	}
	return &progressTracker{
		fn:      fn,
		total:   total,
		minStep: minStep,
	}
}

func (p *progressTracker) add(n int64) {
	if p == nil || n <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.transferred += n
	if p.minStep == 0 || p.transferred-p.lastReported >= p.minStep {
		p.lastReported = p.transferred
		p.reportedOnce = true
		p.fn(p.transferred, p.total)
	}
}

func (p *progressTracker) finish() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	finalTotal := p.total
	if finalTotal < 0 {
		finalTotal = p.transferred
	}
	if !p.reportedOnce || p.lastReported != p.transferred || p.total != finalTotal {
		p.total = finalTotal
		p.lastReported = p.transferred
		p.reportedOnce = true
		p.fn(p.transferred, finalTotal)
	}
}

type byteCounterReader struct {
	r io.Reader
	n *int64
}

func (b *byteCounterReader) Read(p []byte) (int, error) {
	rn, err := b.r.Read(p)
	*b.n += int64(rn)
	return rn, err
}
