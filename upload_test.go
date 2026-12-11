package fs_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/memfs"
)

type nonSeekReader struct{ r io.Reader }

func (n nonSeekReader) Read(p []byte) (int, error) { return n.r.Read(p) }

type spyFS struct {
	fs.FS
	mp           fs.MultipartUploader
	putCalls     atomic.Int32
	lastPutLen   atomic.Int64
	partCalls    atomic.Int32
	abortCalls   atomic.Int32
	failPartNum  int
	lastPartSize atomic.Int64
}

func newSpyFS(base fs.FS) *spyFS {
	mp, _ := fs.AsMultipartUploader(base)
	return &spyFS{FS: base, mp: mp}
}

func (s *spyFS) Put(ctx context.Context, p string, r io.Reader, opts ...fs.PutOption) error {
	s.putCalls.Add(1)
	o := fs.ApplyPutOptions(opts...)
	s.lastPutLen.Store(o.ContentLength)
	return s.FS.Put(ctx, p, r, opts...)
}

func (s *spyFS) InitMultipart(ctx context.Context, p string, opts ...fs.MultipartInitOption) (string, error) {
	return s.mp.InitMultipart(ctx, p, opts...)
}

func (s *spyFS) UploadPart(ctx context.Context, p, uploadID string, partNumber int, r io.Reader, size int64) (fs.MultipartPart, error) {
	s.partCalls.Add(1)
	if partNumber == 1 {
		s.lastPartSize.Store(size)
	}
	if s.failPartNum > 0 && partNumber == s.failPartNum {
		return fs.MultipartPart{}, errors.New("injected part failure")
	}
	return s.mp.UploadPart(ctx, p, uploadID, partNumber, r, size)
}

func (s *spyFS) CompleteMultipart(ctx context.Context, p, uploadID string, parts []fs.MultipartPart) error {
	return s.mp.CompleteMultipart(ctx, p, uploadID, parts)
}

func (s *spyFS) AbortMultipart(ctx context.Context, p, uploadID string) error {
	s.abortCalls.Add(1)
	return s.mp.AbortMultipart(ctx, p, uploadID)
}

func (s *spyFS) ListMultiparts(ctx context.Context, opts ...fs.MultipartListOption) ([]fs.MultipartUpload, error) {
	return s.mp.ListMultiparts(ctx, opts...)
}

func (s *spyFS) ListParts(ctx context.Context, p, uploadID string) ([]fs.MultipartPart, error) {
	return s.mp.ListParts(ctx, p, uploadID)
}

func TestUploadSmallStreamUsesSinglePut(t *testing.T) {
	ctx := context.Background()
	spy := newSpyFS(memfs.New())
	data := bytes.Repeat([]byte("a"), 3<<20) // 3 MiB < 8 MiB default part size

	err := fs.Upload(ctx, spy, "small.bin", nonSeekReader{r: bytes.NewReader(data)}, fs.WithContentType("application/octet-stream"))
	if err != nil {
		t.Fatal(err)
	}
	if spy.putCalls.Load() != 1 || spy.partCalls.Load() != 0 {
		t.Fatalf("putCalls=%d partCalls=%d, want 1 and 0", spy.putCalls.Load(), spy.partCalls.Load())
	}
	if spy.lastPutLen.Load() != int64(len(data)) {
		t.Fatalf("lastPutLen=%d, want %d", spy.lastPutLen.Load(), len(data))
	}
}

func TestUploadZeroBytesUsesSinglePut(t *testing.T) {
	ctx := context.Background()
	spy := newSpyFS(memfs.New())
	if err := fs.Upload(ctx, spy, "empty.txt", nonSeekReader{r: strings.NewReader("")}); err != nil {
		t.Fatal(err)
	}
	if spy.putCalls.Load() != 1 || spy.lastPutLen.Load() != 0 {
		t.Fatalf("putCalls=%d lastPutLen=%d, want 1 and 0", spy.putCalls.Load(), spy.lastPutLen.Load())
	}
}

func TestUploadLargeStreamUsesMultipart(t *testing.T) {
	ctx := context.Background()
	spy := newSpyFS(memfs.New(memfs.WithMinPartSize(fs.MinPartSize)))
	data := make([]byte, 20<<20) // 20 MiB with 8 MiB part size => 3 parts
	for i := range data {
		data[i] = byte(i % 251)
	}

	err := fs.Upload(ctx, spy, "large.bin", nonSeekReader{r: bytes.NewReader(data)},
		fs.WithPartSize(8<<20),
		fs.WithUploadConcurrency(3),
		fs.WithContentType("application/octet-stream"),
		fs.WithMetadata(fs.Metadata{"Author": "alice"}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if spy.putCalls.Load() != 0 || spy.partCalls.Load() != 3 {
		t.Fatalf("putCalls=%d partCalls=%d, want 0 and 3", spy.putCalls.Load(), spy.partCalls.Load())
	}

	rc, err := spy.Get(ctx, "large.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("uploaded content mismatch: got %d bytes, want %d", len(got), len(data))
	}
}

func TestUploadMultipartFailureAborts(t *testing.T) {
	ctx := context.Background()
	spy := newSpyFS(memfs.New(memfs.WithMinPartSize(fs.MinPartSize)))
	spy.failPartNum = 2
	data := bytes.Repeat([]byte("z"), 18<<20)

	err := fs.Upload(ctx, spy, "fail.bin", nonSeekReader{r: bytes.NewReader(data)}, fs.WithPartSize(8<<20))
	if err == nil {
		t.Fatal("expected upload error when part 2 fails")
	}
	if spy.abortCalls.Load() != 1 {
		t.Fatalf("abortCalls=%d, want 1", spy.abortCalls.Load())
	}
	uploads, err := spy.ListMultiparts(ctx)
	if err != nil || len(uploads) != 0 {
		t.Fatalf("leftover multiparts = %v, err=%v", uploads, err)
	}
}

func TestUploadAutoGrowsPartSizeForHugeContentLength(t *testing.T) {
	got := fs.ComputePartSize(8<<20, 100<<30) // 100 GiB with 10000 max parts -> >= 10.74 MiB
	minNeeded := (int64(100<<30) + fs.MaxMultipartParts - 1) / fs.MaxMultipartParts
	if got < minNeeded {
		t.Fatalf("ComputePartSize(8MiB, 100GiB) = %d, want >= %d", got, minNeeded)
	}
	if got*(fs.MaxMultipartParts) < int64(100<<30) {
		t.Fatalf("partSize %d cannot cover 100 GiB in %d parts", got, fs.MaxMultipartParts)
	}
}

type directStreamFS struct {
	fs.FS
	gotReader io.Reader
	gotLength int64
}

func (d *directStreamFS) Put(ctx context.Context, p string, r io.Reader, opts ...fs.PutOption) error {
	o := fs.ApplyPutOptions(opts...)
	d.gotReader = r
	d.gotLength = o.ContentLength
	return d.FS.Put(ctx, p, r, opts...)
}

func TestUploadKnownSmallContentLengthStreamsDirectly(t *testing.T) {
	ctx := context.Background()
	spy := &directStreamFS{FS: memfs.New()}
	src := strings.NewReader("known-small-stream")
	if err := fs.Upload(ctx, spy, "direct.txt", src, fs.WithContentLength(int64(src.Len()))); err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if spy.gotReader != src {
		t.Fatalf("expected Upload with known ContentLength <= partSize to pass reader directly without buffering")
	}
	if spy.gotLength != int64(len("known-small-stream")) {
		t.Fatalf("got ContentLength = %d, want %d", spy.gotLength, len("known-small-stream"))
	}
}
