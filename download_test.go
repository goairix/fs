package fs_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/memfs"
)

// memWriterAt 并发安全的内存 io.WriterAt 测试辅助实现。
type memWriterAt struct {
	mu  sync.Mutex
	buf []byte
}

func (m *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	end := int(off) + len(p)
	if end > len(m.buf) {
		grown := make([]byte, end)
		copy(grown, m.buf)
		m.buf = grown
	}
	copy(m.buf[off:end], p)
	return len(p), nil
}

func (m *memWriterAt) Bytes() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]byte, len(m.buf))
	copy(out, m.buf)
	return out
}

func TestDownloadSizes(t *testing.T) {
	ctx := context.Background()

	// 验证下载 WithPartSize 允许小于 5 MiB（不套用上传 MinPartSize 下限）
	if got := fs.ApplyDownloadOptions(fs.WithPartSize(64 << 10)).PartSize; got != 64<<10 {
		t.Fatalf("ApplyDownloadOptions(64KiB).PartSize = %d, want %d", got, 64<<10)
	}

	m := memfs.New()
	defer func() { _ = m.Close() }()

	cases := []struct {
		name string
		size int
	}{
		{name: "zero", size: 0},
		{name: "single_stream", size: 12 << 10},
		{name: "multipart_1mb", size: 1 << 20},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := make([]byte, tc.size)
			for i := range payload {
				payload[i] = byte((i*31 + 7) & 0xFF)
			}
			p := "dl/" + tc.name + ".bin"
			if err := m.Put(ctx, p, bytes.NewReader(payload)); err != nil {
				t.Fatal(err)
			}

			var dst memWriterAt
			var events [][2]int64
			info, err := fs.Download(ctx, m, p, &dst,
				fs.WithPartSize(64<<10),
				fs.WithDownloadConcurrency(4),
				fs.WithProgress(func(transferred, total int64) {
					events = append(events, [2]int64{transferred, total})
				}),
			)
			if err != nil {
				t.Fatalf("Download(%s): %v", tc.name, err)
			}
			if info.Size != int64(tc.size) {
				t.Fatalf("info.Size = %d, want %d", info.Size, tc.size)
			}
			if sha256HexBytes(dst.Bytes()) != sha256HexBytes(payload) {
				t.Fatalf("payload mismatch for %s (got %dB want %dB)", tc.name, len(dst.Bytes()), len(payload))
			}
			if len(events) == 0 {
				t.Fatalf("expected progress callback for %s", tc.name)
			}
			last := events[len(events)-1]
			if last[0] != int64(tc.size) || last[1] != int64(tc.size) {
				t.Fatalf("final progress = (%d, %d), want (%d, %d)", last[0], last[1], tc.size, tc.size)
			}
		})
	}
}

type truncatingRangeFS struct {
	fs.FS
	truncateOffset int64
}

func (tr *truncatingRangeFS) Get(ctx context.Context, p string, opts ...fs.GetOption) (io.ReadCloser, error) {
	o := fs.ApplyGetOptions(opts...)
	rc, err := tr.FS.Get(ctx, p, opts...)
	if err != nil {
		return nil, err
	}
	if o.Range != nil && o.Range.Offset == tr.truncateOffset && o.Range.Length > 1 {
		return struct {
			io.Reader
			io.Closer
		}{
			Reader: io.LimitReader(rc, o.Range.Length-1),
			Closer: rc,
		}, nil
	}
	return rc, nil
}

func TestDownloadTruncatedPartFails(t *testing.T) {
	ctx := context.Background()
	m := memfs.New()
	defer func() { _ = m.Close() }()

	if err := m.Put(ctx, "t.bin", bytes.NewReader(bytes.Repeat([]byte("a"), 256<<10))); err != nil {
		t.Fatal(err)
	}
	wrapped := &truncatingRangeFS{FS: m, truncateOffset: 64 << 10}
	var dst memWriterAt
	_, err := fs.Download(ctx, wrapped, "t.bin", &dst, fs.WithPartSize(64<<10), fs.WithDownloadConcurrency(2))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated part err = %v, want io.ErrUnexpectedEOF", err)
	}
}

type mutatingOnGetFS struct {
	fs.FS
	once sync.Once
}

func (mu *mutatingOnGetFS) Get(ctx context.Context, p string, opts ...fs.GetOption) (io.ReadCloser, error) {
	rc, err := mu.FS.Get(ctx, p, opts...)
	if err != nil {
		return nil, err
	}
	mu.once.Do(func() {
		_ = mu.Put(ctx, p, bytes.NewReader(bytes.Repeat([]byte("B"), 256<<10)))
	})
	return rc, nil
}

func TestDownloadDetectsETagChange(t *testing.T) {
	ctx := context.Background()
	m := memfs.New()
	defer func() { _ = m.Close() }()

	if err := m.Put(ctx, "mut.bin", bytes.NewReader(bytes.Repeat([]byte("A"), 256<<10))); err != nil {
		t.Fatal(err)
	}
	wrapped := &mutatingOnGetFS{FS: m}
	var dst memWriterAt
	if _, err := fs.Download(ctx, wrapped, "mut.bin", &dst, fs.WithPartSize(64<<10), fs.WithDownloadConcurrency(2)); err == nil {
		t.Fatal("expected error when remote ETag changes mid-download, got nil")
	}
}

type countingFailPartFS struct {
	fs.FS
	failOffset    atomic.Int64 // >= 0 时命中该 offset 报错一次并重置为 -1
	clearETag     atomic.Bool
	getCount      atomic.Int64
	mu            sync.Mutex
	offsetHistory []int64
}

func (c *countingFailPartFS) Stat(ctx context.Context, p string) (*fs.ObjectInfo, error) {
	info, err := c.FS.Stat(ctx, p)
	if err != nil || info == nil {
		return info, err
	}
	if c.clearETag.Load() {
		cp := *info
		cp.ETag = ""
		return &cp, nil
	}
	return info, nil
}

func (c *countingFailPartFS) Get(ctx context.Context, p string, opts ...fs.GetOption) (io.ReadCloser, error) {
	o := fs.ApplyGetOptions(opts...)
	off := int64(0)
	if o.Range != nil {
		off = o.Range.Offset
	}
	c.getCount.Add(1)
	c.mu.Lock()
	c.offsetHistory = append(c.offsetHistory, off)
	c.mu.Unlock()
	if target := c.failOffset.Load(); target >= 0 && off == target {
		if c.failOffset.CompareAndSwap(target, -1) {
			return nil, errors.New("injected range error")
		}
	}
	return c.FS.Get(ctx, p, opts...)
}

func TestDownloadToFileAtomicAndResume(t *testing.T) {
	ctx := context.Background()
	m := memfs.New()
	defer func() { _ = m.Close() }()

	const partSize = 64 << 10
	const totalSize = partSize * 4
	payloadV1 := make([]byte, totalSize)
	for i := range payloadV1 {
		payloadV1[i] = byte((i*13 + 3) & 0xFF)
	}
	if err := m.Put(ctx, "file.bin", bytes.NewReader(payloadV1)); err != nil {
		t.Fatal(err)
	}

	// 1. 不存在的多级父目录自动创建，且无临时文件残留
	baseDir := t.TempDir()
	outPath := filepath.Join(baseDir, "nested", "dir", "file.bin")
	if _, err := fs.DownloadToFile(ctx, m, "file.bin", outPath, fs.WithPartSize(partSize)); err != nil {
		t.Fatalf("DownloadToFile: %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil || sha256HexBytes(got) != sha256HexBytes(payloadV1) {
		t.Fatalf("downloaded file mismatch: len=%d err=%v", len(got), err)
	}
	entries, err := os.ReadDir(filepath.Dir(outPath))
	if err != nil || len(entries) != 1 || entries[0].Name() != "file.bin" {
		t.Fatalf("unexpected leftover files in dir: %+v, err=%v", entries, err)
	}

	// 2. 非续传模式并发下载到同一路径互不冲突
	concPath := filepath.Join(baseDir, "conc.bin")
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = fs.DownloadToFile(ctx, m, "file.bin", concPath, fs.WithPartSize(partSize), fs.WithDownloadConcurrency(2))
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent DownloadToFile[%d] failed: %v", i, e)
		}
	}
	gotConc, err := os.ReadFile(concPath)
	if err != nil || sha256HexBytes(gotConc) != sha256HexBytes(payloadV1) {
		t.Fatalf("concurrent file mismatch: len=%d err=%v", len(gotConc), err)
	}

	// 3. WithResume(true)：第 3 片失败后重跑，已完成分片不再重复 Get
	spy := &countingFailPartFS{FS: m}
	spy.failOffset.Store(partSize * 2) // 第 3 片（index 2）失败
	resumePath := filepath.Join(baseDir, "resume.bin")
	if _, rerr := fs.DownloadToFile(ctx, spy, "file.bin", resumePath,
		fs.WithPartSize(partSize),
		fs.WithDownloadConcurrency(1), // 顺序下载保证前 2 片一定已完成
		fs.WithResume(true),
	); rerr == nil {
		t.Fatal("expected first attempt to fail on part 3")
	}
	callsAfterFirst := spy.getCount.Load()
	if callsAfterFirst != 3 {
		t.Fatalf("expected 3 Get calls before failure (parts 0,1,2), got %d", callsAfterFirst)
	}
	if _, rerr := fs.DownloadToFile(ctx, spy, "file.bin", resumePath,
		fs.WithPartSize(partSize),
		fs.WithDownloadConcurrency(1),
		fs.WithResume(true),
	); rerr != nil {
		t.Fatalf("resumed DownloadToFile failed: %v", rerr)
	}
	// 仅补下第 3、4 片，总共 3 + 2 = 5 次 Get
	if totalCalls := spy.getCount.Load(); totalCalls != 5 {
		t.Fatalf("resume Get calls = %d, want 5 (parts 0,1 skipped)", totalCalls)
	}
	gotResume, err := os.ReadFile(resumePath)
	if err != nil || sha256HexBytes(gotResume) != sha256HexBytes(payloadV1) {
		t.Fatalf("resumed file mismatch")
	}

	// 4. 远端 ETag 变化后 WithResume(true) 自动作废旧进度全量重下
	spy2 := &countingFailPartFS{FS: m}
	spy2.failOffset.Store(partSize * 2)
	etagPath := filepath.Join(baseDir, "etag-change.bin")
	if _, rerr := fs.DownloadToFile(ctx, spy2, "file.bin", etagPath,
		fs.WithPartSize(partSize), fs.WithDownloadConcurrency(1), fs.WithResume(true),
	); rerr == nil {
		t.Fatal("expected injected error")
	}
	payloadV2 := bytes.Repeat([]byte("Z"), totalSize)
	if perr := m.Put(ctx, "file.bin", bytes.NewReader(payloadV2)); perr != nil {
		t.Fatal(perr)
	}
	beforeRetry := spy2.getCount.Load()
	if _, rerr := fs.DownloadToFile(ctx, spy2, "file.bin", etagPath,
		fs.WithPartSize(partSize), fs.WithDownloadConcurrency(1), fs.WithResume(true),
	); rerr != nil {
		t.Fatalf("DownloadToFile after ETag change failed: %v", rerr)
	}
	if retryCalls := spy2.getCount.Load() - beforeRetry; retryCalls != 4 {
		t.Fatalf("expected all 4 parts re-downloaded after ETag change, got %d calls", retryCalls)
	}
	gotV2, err := os.ReadFile(etagPath)
	if err != nil || sha256HexBytes(gotV2) != sha256HexBytes(payloadV2) {
		t.Fatalf("etag-changed file mismatch")
	}

	// 5. 远端 ETag == "" 时 WithResume(true) 回退全量重下
	spy3 := &countingFailPartFS{FS: m}
	spy3.clearETag.Store(true)
	spy3.failOffset.Store(-1)
	noETagPath := filepath.Join(baseDir, "no-etag.bin")
	if _, rerr := fs.DownloadToFile(ctx, spy3, "file.bin", noETagPath,
		fs.WithPartSize(partSize), fs.WithDownloadConcurrency(2), fs.WithResume(true),
	); rerr != nil {
		t.Fatalf("DownloadToFile with empty ETag failed: %v", rerr)
	}
	gotNoETag, err := os.ReadFile(noETagPath)
	if err != nil || sha256HexBytes(gotNoETag) != sha256HexBytes(payloadV2) {
		t.Fatalf("no-etag file mismatch: %v", fmt.Sprintf("len=%d err=%v", len(gotNoETag), err))
	}
}
