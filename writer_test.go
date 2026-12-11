package fs_test

import (
	"context"
	"errors"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/memfs"
)

type errPutFS struct {
	fs.FS
	err error
}

func (e *errPutFS) Put(ctx context.Context, p string, r io.Reader, opts ...fs.PutOption) error {
	_, _ = io.Copy(io.Discard, r)
	return e.err
}

func TestOpenWriterStreamingAndIdempotentClose(t *testing.T) {
	ctx := context.Background()
	m := memfs.New()
	before := runtime.NumGoroutine()

	w := fs.OpenWriter(ctx, m, "stream.txt", fs.WithContentType("text/plain"))
	if _, err := w.Write([]byte("hello ")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// Second Close must be idempotent.
	if err := w.Close(); err != nil {
		t.Fatalf("second Close err = %v", err)
	}

	rc, err := m.Get(ctx, "stream.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello world" {
		t.Fatalf("got %q, want hello world", got)
	}

	// Put error must propagate on Close and repeat identically on second Close.
	wantErr := errors.New("put failed")
	ew := fs.OpenWriter(ctx, &errPutFS{FS: m, err: wantErr}, "bad.txt")
	_, _ = ew.Write([]byte("abc"))
	if err := ew.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("Close err = %v, want %v", err, wantErr)
	}
	if err := ew.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("second Close err = %v, want %v", err, wantErr)
	}

	// Context cancellation unblocks Write and leaves no leaked goroutines.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	cw := fs.OpenWriter(cancelCtx, m, "canceled.txt")
	if _, err := cw.Write([]byte("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Write on canceled ctx err = %v, want context.Canceled", err)
	}
	_ = cw.Close()

	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before+1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before+1 {
		t.Fatalf("goroutine leak: before=%d after=%d", before, after)
	}
}
