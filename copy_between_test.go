package fs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/driver/local"
	"github.com/goairix/fs/v2/memfs"
)

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// nonComparableFS 包含不可比较的切片字段，用于验证 CopyBetween 不做 srcFS == dstFS 直接比较（避免 panic）。
type nonComparableFS struct {
	fs.FS
	tag []byte
}

// shortGetFS 在 Get 返回比 Stat 少 shortBy 字节的流，模拟源对象在读取期间被截断。
type shortGetFS struct {
	fs.FS
	shortBy int64
}

func (s *shortGetFS) Get(ctx context.Context, p string, opts ...fs.GetOption) (io.ReadCloser, error) {
	info, err := s.Stat(ctx, p)
	if err != nil {
		return nil, err
	}
	rc, err := s.FS.Get(ctx, p, opts...)
	if err != nil {
		return nil, err
	}
	limit := info.Size - s.shortBy
	if limit < 0 {
		limit = 0
	}
	return struct {
		io.Reader
		io.Closer
	}{
		Reader: io.LimitReader(rc, limit),
		Closer: rc,
	}, nil
}

func TestCopyBetweenMemToMem(t *testing.T) {
	ctx := context.Background()
	src := memfs.New(memfs.WithMinPartSize(fs.MinPartSize))
	dst := memfs.New(memfs.WithMinPartSize(fs.MinPartSize))
	defer func() {
		_ = src.Close()
		_ = dst.Close()
	}()

	size := int(fs.MinPartSize*2 + fs.MinPartSize/2)
	payload := bytes.Repeat([]byte("M"), size)
	if err := src.Put(ctx, "video/data.bin", bytes.NewReader(payload),
		fs.WithContentType("video/mp4"),
		fs.WithMetadata(fs.Metadata{"owner": "team-a"}),
	); err != nil {
		t.Fatal(err)
	}

	var events [][2]int64
	if err := fs.CopyBetween(ctx, src, "video/data.bin", dst, "backup/data.bin",
		fs.WithPartSize(fs.MinPartSize),
		fs.WithUploadConcurrency(3),
		fs.WithProgress(func(transferred, total int64) {
			events = append(events, [2]int64{transferred, total})
		}),
	); err != nil {
		t.Fatalf("CopyBetween failed: %v", err)
	}

	info, err := dst.Stat(ctx, "backup/data.bin")
	if err != nil {
		t.Fatalf("dst Stat: %v", err)
	}
	if info.Size != int64(size) || info.ContentType != "video/mp4" || info.Metadata["owner"] != "team-a" {
		t.Fatalf("unexpected dst info: %+v", info)
	}
	rc, err := dst.Get(ctx, "backup/data.bin")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || sha256HexBytes(got) != sha256HexBytes(payload) {
		t.Fatalf("dst payload mismatch: len=%d err=%v", len(got), err)
	}
	if len(events) == 0 || events[len(events)-1][0] != int64(size) || events[len(events)-1][1] != int64(size) {
		t.Fatalf("unexpected progress events: %v", events)
	}
}

func TestCopyBetweenMemToLocal(t *testing.T) {
	ctx := context.Background()
	src := memfs.New()
	dst, err := local.New(local.Config{RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = src.Close()
		_ = dst.Close()
	}()

	content := "hello copy between local"
	if perr := src.Put(ctx, "docs/a.txt", strings.NewReader(content), fs.WithContentType("text/plain")); perr != nil {
		t.Fatal(perr)
	}
	if cerr := fs.CopyBetween(ctx, src, "docs/a.txt", dst, "copied/a.txt"); cerr != nil {
		t.Fatalf("CopyBetween mem->local: %v", cerr)
	}
	info, err := dst.Stat(ctx, "copied/a.txt")
	if err != nil || info.Size != int64(len(content)) {
		t.Fatalf("dst Stat = (%+v, %v)", info, err)
	}
	rc, err := dst.Get(ctx, "copied/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != content {
		t.Fatalf("dst content = %q, want %q", got, content)
	}
}

func TestCopyBetweenOverwriteFalseAndErrors(t *testing.T) {
	ctx := context.Background()
	src := memfs.New()
	dst := memfs.New()
	defer func() {
		_ = src.Close()
		_ = dst.Close()
	}()

	if err := src.Put(ctx, "a.txt", strings.NewReader("src")); err != nil {
		t.Fatal(err)
	}
	if err := dst.Put(ctx, "b.txt", strings.NewReader("existing")); err != nil {
		t.Fatal(err)
	}
	if err := src.Mkdir(ctx, "mydir"); err != nil {
		t.Fatal(err)
	}

	if err := fs.CopyBetween(ctx, src, "a.txt", dst, "b.txt", fs.WithOverwrite(false)); !errors.Is(err, fs.ErrAlreadyExists) {
		t.Fatalf("Overwrite=false err = %v, want ErrAlreadyExists", err)
	}
	if err := fs.CopyBetween(ctx, src, "missing.txt", dst, "c.txt"); !errors.Is(err, fs.ErrNotFound) {
		t.Fatalf("missing src err = %v, want ErrNotFound", err)
	}
	if err := fs.CopyBetween(ctx, src, "mydir", dst, "c.txt"); !errors.Is(err, fs.ErrIsDir) {
		t.Fatalf("dir src err = %v, want ErrIsDir", err)
	}
	if err := fs.CopyBetween(ctx, src, "", dst, "c.txt"); !errors.Is(err, fs.ErrInvalidPath) {
		t.Fatalf("empty srcPath err = %v, want ErrInvalidPath", err)
	}
	if err := fs.CopyBetween(ctx, nil, "a.txt", dst, "c.txt"); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("nil srcFS err = %v, want ErrInvalidArgument", err)
	}

	// 不可比较结构体 FS 不应 panic
	nc := nonComparableFS{FS: src, tag: []byte("x")}
	if err := fs.CopyBetween(ctx, nc, "a.txt", nc, "a-copy.txt"); err != nil {
		t.Fatalf("CopyBetween nonComparableFS: %v", err)
	}
}

func TestCopyBetweenShortSourceFails(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "single_put", size: 4096},
		{name: "multipart", size: int(fs.MinPartSize*2 + 1024)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawSrc := memfs.New()
			dst := memfs.New(memfs.WithMinPartSize(fs.MinPartSize))
			defer func() {
				_ = rawSrc.Close()
				_ = dst.Close()
			}()

			if err := rawSrc.Put(ctx, "src.bin", bytes.NewReader(bytes.Repeat([]byte("s"), tc.size))); err != nil {
				t.Fatal(err)
			}
			src := &shortGetFS{FS: rawSrc, shortBy: 1}

			err := fs.CopyBetween(ctx, src, "src.bin", dst, "dst.bin", fs.WithPartSize(fs.MinPartSize))
			if err == nil {
				t.Fatalf("expected error for truncated source (%s), got nil", tc.name)
			}
			if exists, eerr := dst.Exists(ctx, "dst.bin"); eerr != nil || exists {
				t.Fatalf("dst.bin should not exist after truncated source: exists=%v err=%v", exists, eerr)
			}
			up, _ := fs.AsMultipartUploader(dst)
			if uploads, lerr := up.ListMultiparts(ctx); lerr != nil || len(uploads) != 0 {
				t.Fatalf("leftover multiparts after failed CopyBetween: %+v, err=%v", uploads, lerr)
			}
		})
	}
}
