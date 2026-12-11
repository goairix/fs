package fstest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	stdtest "testing/fstest"

	"github.com/goairix/fs/v2"
)

type plainReader struct{ r io.Reader }

func (p plainReader) Read(b []byte) (int, error) { return p.r.Read(b) }

func readAllClose(t *testing.T, rc io.ReadCloser) []byte {
	t.Helper()
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("io.ReadAll failed: %v", err)
	}
	return data
}

func runBasicCRUD(t *testing.T, fsys fs.FS, cfg config) {
	ctx := context.Background()

	// Empty file
	if err := fsys.Put(ctx, "empty.txt", strings.NewReader("")); err != nil {
		t.Fatalf("Put empty file: %v", err)
	}
	info, err := fsys.Stat(ctx, "empty.txt")
	if err != nil {
		t.Fatalf("Stat empty file: %v", err)
	}
	if info.Path != "empty.txt" || info.Name != "empty.txt" || info.Size != 0 || info.IsDir {
		t.Fatalf("unexpected empty file Stat: %+v", info)
	}
	rc, err := fsys.Get(ctx, "empty.txt")
	if err != nil {
		t.Fatalf("Get empty file: %v", err)
	}
	if got := readAllClose(t, rc); len(got) != 0 {
		t.Fatalf("empty file content len = %d, want 0", len(got))
	}

	// Binary file with implicit parent dirs + overwrite
	binData := []byte{0x00, 0x01, 0x02, 0xFF, 0xFE, 0x10}
	if err = fsys.Put(ctx, "nested/deep/data.bin", bytes.NewReader(binData),
		fs.WithContentType("application/octet-stream"),
	); err != nil {
		t.Fatalf("Put binary: %v", err)
	}
	rc, err = fsys.Get(ctx, "nested/deep/data.bin")
	if err != nil {
		t.Fatalf("Get binary: %v", err)
	}
	if got := readAllClose(t, rc); !bytes.Equal(got, binData) {
		t.Fatalf("binary mismatch: got %x want %x", got, binData)
	}

	// Overwrite with text + auto-inferred content type
	if err = fsys.Put(ctx, "nested/deep/hello.txt", strings.NewReader("version 1")); err != nil {
		t.Fatalf("Put v1: %v", err)
	}
	if err = fsys.Put(ctx, "nested/deep/hello.txt", strings.NewReader("version 2")); err != nil {
		t.Fatalf("Put v2: %v", err)
	}
	rc, err = fsys.Get(ctx, "nested/deep/hello.txt")
	if err != nil {
		t.Fatalf("Get v2: %v", err)
	}
	if got := string(readAllClose(t, rc)); got != "version 2" {
		t.Fatalf("overwrite content = %q, want version 2", got)
	}
	info, err = fsys.Stat(ctx, "nested/deep/hello.txt")
	if err != nil {
		t.Fatalf("Stat hello.txt: %v", err)
	}
	if info.ContentType != "" && !strings.HasPrefix(info.ContentType, "text/plain") {
		t.Fatalf("inferred ContentType = %q, want text/plain*", info.ContentType)
	}

	// Unknown-length non-seekable stream Put
	streamSize := cfg.minPartSize + 1024
	if streamSize > 6<<20 {
		streamSize = 6 << 20
	}
	streamPayload := bytes.Repeat([]byte("S"), int(streamSize))
	if err = fsys.Put(ctx, "stream/nonseek.bin", plainReader{r: bytes.NewReader(streamPayload)}); err != nil {
		t.Fatalf("Put non-seekable stream (%d bytes): %v", streamSize, err)
	}
	rc, err = fsys.Get(ctx, "stream/nonseek.bin")
	if err != nil {
		t.Fatalf("Get non-seekable stream: %v", err)
	}
	if got := readAllClose(t, rc); !bytes.Equal(got, streamPayload) {
		t.Fatalf("non-seekable stream content mismatch: got %d bytes want %d", len(got), len(streamPayload))
	}

	// Exists & NotFound
	exists, err := fsys.Exists(ctx, "nested/deep/hello.txt")
	if err != nil || !exists {
		t.Fatalf("Exists(existing) = (%v, %v), want (true, nil)", exists, err)
	}
	exists, err = fsys.Exists(ctx, "does/not/exist.txt")
	if err != nil || exists {
		t.Fatalf("Exists(missing) = (%v, %v), want (false, nil)", exists, err)
	}
	if _, err = fsys.Stat(ctx, "does/not/exist.txt"); !errors.Is(err, fs.ErrNotFound) {
		t.Fatalf("Stat(missing) err = %v, want ErrNotFound", err)
	}
	if _, err = fsys.Get(ctx, "does/not/exist.txt"); !errors.Is(err, fs.ErrNotFound) {
		t.Fatalf("Get(missing) err = %v, want ErrNotFound", err)
	}

	// Copy & Move
	if err = fsys.Copy(ctx, "nested/deep/hello.txt", "copied/hello.txt"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	rc, err = fsys.Get(ctx, "copied/hello.txt")
	if err != nil {
		t.Fatalf("Get copied: %v", err)
	}
	if got := string(readAllClose(t, rc)); got != "version 2" {
		t.Fatalf("copied content = %q, want version 2", got)
	}
	if err = fsys.Copy(ctx, "missing.txt", "dst.txt"); !errors.Is(err, fs.ErrNotFound) {
		t.Fatalf("Copy(missing) err = %v, want ErrNotFound", err)
	}

	if err = fsys.Move(ctx, "copied/hello.txt", "moved/hello.txt"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if ok, e := fsys.Exists(ctx, "copied/hello.txt"); e != nil || ok {
		t.Fatalf("moved src still exists: ok=%v err=%v", ok, e)
	}
	rc, err = fsys.Get(ctx, "moved/hello.txt")
	if err != nil {
		t.Fatalf("Get moved: %v", err)
	}
	if got := string(readAllClose(t, rc)); got != "version 2" {
		t.Fatalf("moved content = %q, want version 2", got)
	}

	// Delete & idempotent Delete
	if err = fsys.Delete(ctx, "moved/hello.txt"); err != nil {
		t.Fatalf("Delete existing: %v", err)
	}
	if err = fsys.Delete(ctx, "moved/hello.txt"); err != nil {
		t.Fatalf("Delete missing should be idempotent, got: %v", err)
	}
	if err = fsys.Delete(ctx, "never/existed.txt"); err != nil {
		t.Fatalf("Delete never-existed should be idempotent, got: %v", err)
	}
}

func runByteRange(t *testing.T, fsys fs.FS) {
	ctx := context.Background()
	content := "0123456789abcdef" // 16 bytes
	if err := fsys.Put(ctx, "range.txt", strings.NewReader(content)); err != nil {
		t.Fatalf("Put range.txt: %v", err)
	}

	cases := []struct {
		name   string
		offset int64
		length int64
		want   string
	}{
		{"head", 0, 4, "0123"},
		{"middle", 4, 6, "456789"},
		{"tail_negative_len", 10, -1, "abcdef"},
		{"tail_clamped", 12, 100, "cdef"},
		{"zero_length", 5, 0, ""},
		{"offset_at_eof", 16, 10, ""},
		{"offset_at_eof_neg", 16, -1, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc, err := fsys.Get(ctx, "range.txt", fs.WithRange(tc.offset, tc.length))
			if err != nil {
				t.Fatalf("Get range(%d,%d) err = %v", tc.offset, tc.length, err)
			}
			if got := string(readAllClose(t, rc)); got != tc.want {
				t.Fatalf("range(%d,%d) = %q, want %q", tc.offset, tc.length, got, tc.want)
			}
		})
	}

	if _, err := fsys.Get(ctx, "range.txt", fs.WithRange(-1, 5)); !errors.Is(err, fs.ErrInvalidRange) {
		t.Fatalf("Get negative offset err = %v, want ErrInvalidRange", err)
	}
	if _, err := fsys.Get(ctx, "range.txt", fs.WithRange(17, 5)); !errors.Is(err, fs.ErrInvalidRange) {
		t.Fatalf("Get offset > size err = %v, want ErrInvalidRange", err)
	}
}

func runInvalidPaths(t *testing.T, fsys fs.FS) {
	ctx := context.Background()
	invalid := []string{"../escape.txt", "a/../b.txt", "a/./b.txt", "a\\b.txt", "a\x00b.txt"}
	for _, p := range invalid {
		if err := fsys.Put(ctx, p, strings.NewReader("x")); !errors.Is(err, fs.ErrInvalidPath) {
			t.Errorf("Put(%q) err = %v, want ErrInvalidPath", p, err)
		}
		if _, err := fsys.Get(ctx, p); !errors.Is(err, fs.ErrInvalidPath) {
			t.Errorf("Get(%q) err = %v, want ErrInvalidPath", p, err)
		}
		if _, err := fsys.Stat(ctx, p); !errors.Is(err, fs.ErrInvalidPath) {
			t.Errorf("Stat(%q) err = %v, want ErrInvalidPath", p, err)
		}
		if err := fsys.Delete(ctx, p); !errors.Is(err, fs.ErrInvalidPath) {
			t.Errorf("Delete(%q) err = %v, want ErrInvalidPath", p, err)
		}
	}
	if err := fsys.DeleteDir(ctx, ""); !errors.Is(err, fs.ErrInvalidPath) {
		t.Errorf("DeleteDir('') err = %v, want ErrInvalidPath", err)
	}
}

func runToIOFS(t *testing.T, fsys fs.FS) {
	ctx := context.Background()
	files := map[string]string{
		"alpha.txt":     "alpha",
		"sub/beta.txt":  "beta",
		"sub/deep/c.go": "package c",
	}
	for p, body := range files {
		if err := fsys.Put(ctx, p, strings.NewReader(body)); err != nil {
			t.Fatalf("Put %s: %v", p, err)
		}
	}
	if err := stdtest.TestFS(fs.ToIOFS(ctx, fsys), "alpha.txt", "sub/beta.txt", "sub/deep/c.go"); err != nil {
		t.Fatalf("testing/fstest.TestFS: %v", err)
	}
}
