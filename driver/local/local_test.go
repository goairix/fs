package local_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/driver/local"
	"github.com/goairix/fs/v2/fstest"
)

func TestLocalConformance(t *testing.T) {
	fstest.Run(
		t,
		func(t *testing.T) fs.FS {
			d, err := local.New(local.Config{
				RootPath: t.TempDir(),
				BaseURL:  "https://files.example.com/static",
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Close() })
			return d
		},
		fstest.WithMinPartSize(1),
		fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
			d, err := local.New(local.Config{
				RootPath: t.TempDir(),
				SubPath:  subPath,
				BaseURL:  "https://files.example.com/static",
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Close() })
			return d
		}),
	)
}

func TestLocalSymlinkEscapeAndInternalDirHidden(t *testing.T) {
	ctx := context.Background()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0644); err != nil {
		t.Fatal(err)
	}

	rootDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(rootDir, "escape")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	d, err := local.New(local.Config{RootPath: rootDir})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	// Symlink escape attempts must fail and leave outside file untouched.
	if _, err = d.Get(ctx, "escape/secret.txt"); err == nil {
		t.Fatal("Get through symlink succeeded, want error")
	}
	if err = d.Put(ctx, "escape/pwn.txt", strings.NewReader("bad")); err == nil {
		t.Fatal("Put through symlink succeeded, want error")
	}
	if _, err = d.Stat(ctx, "escape/secret.txt"); err == nil {
		t.Fatal("Stat through symlink succeeded, want error")
	}
	if err = d.Delete(ctx, "escape/secret.txt"); err == nil {
		t.Fatal("Delete through symlink succeeded, want error")
	}
	data, err := os.ReadFile(outsideFile)
	if err != nil || string(data) != "top-secret" {
		t.Fatalf("outside file altered: data=%q err=%v", data, err)
	}

	// Internal .fs directory must be hidden from List("") and rejected in user paths.
	if err = d.Put(ctx, ".fs/hijack", strings.NewReader("x")); !errors.Is(err, fs.ErrInvalidPath) {
		t.Fatalf("Put(.fs/hijack) err = %v, want ErrInvalidPath", err)
	}
	if err = d.Put(ctx, "visible.txt", strings.NewReader("ok")); err != nil {
		t.Fatal(err)
	}
	res, err := d.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range res.Items {
		if item.Path == ".fs" || strings.HasPrefix(item.Path, ".fs/") {
			t.Fatalf("List('') exposed internal dir: %+v", item)
		}
	}
}

func TestLocalCapabilitiesAndURLResolverToggle(t *testing.T) {
	dNoURL, err := local.New(local.Config{RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dNoURL.Close() }()

	if _, ok := fs.AsURLResolver(dNoURL); ok {
		t.Fatal("local without BaseURL must not implement URLResolver")
	}
	if _, ok := fs.AsURLSigner(dNoURL); ok {
		t.Fatal("local must not implement URLSigner")
	}
	if _, ok := fs.AsMetadataUpdater(dNoURL); ok {
		t.Fatal("local must not implement MetadataUpdater")
	}
	if _, ok := fs.AsNativeFileFS(dNoURL); !ok {
		t.Fatal("local must implement NativeFileFS")
	}

	dWithURL, err := local.New(local.Config{RootPath: t.TempDir(), BaseURL: "https://files.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dWithURL.Close() }()
	if _, ok := fs.AsURLResolver(dWithURL); !ok {
		t.Fatal("local with BaseURL must implement URLResolver")
	}
}

func TestLocalMultipartMD5ExternalTempDirAndNonBlockingMerge(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	externalTemp := t.TempDir() // simulates separate mount / disk

	d, err := local.New(local.Config{
		RootPath: rootDir,
		TempDir:  externalTemp,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	up, ok := fs.AsMultipartUploader(d)
	if !ok {
		t.Fatal("local must implement MultipartUploader")
	}

	// Verify part ETag is hex MD5 (not a file path) and completes with 0644 perms from external TempDir.
	id, err := up.InitMultipart(ctx, "merged/file.bin")
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("M"), 16<<20) // 16 MiB
	wantSum := md5.Sum(payload)
	wantETag := hex.EncodeToString(wantSum[:])

	part, err := up.UploadPart(ctx, "merged/file.bin", id, 1, bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if part.ETag != wantETag {
		t.Fatalf("part.ETag = %q, want MD5 %q", part.ETag, wantETag)
	}

	// Start a second upload concurrently while CompleteMultipart runs.
	id2, err := up.InitMultipart(ctx, "other/small.bin")
	if err != nil {
		t.Fatal(err)
	}
	doneComplete := make(chan error, 1)
	go func() {
		doneComplete <- up.CompleteMultipart(ctx, "merged/file.bin", id, []fs.MultipartPart{part})
	}()

	start := time.Now()
	if _, err = up.UploadPart(ctx, "other/small.bin", id2, 1, strings.NewReader("hi"), 2); err != nil {
		t.Fatalf("concurrent UploadPart failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("concurrent UploadPart took %v, expected < 1s", elapsed)
	}
	if err = <-doneComplete; err != nil {
		t.Fatalf("CompleteMultipart failed: %v", err)
	}
	_ = up.AbortMultipart(ctx, "other/small.bin", id2)

	info, err := d.Stat(ctx, "merged/file.bin")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode.Perm() != 0644 {
		t.Fatalf("completed file mode = %o, want 0644", info.Mode.Perm())
	}

	// NativeFileFS OpenFile check
	native, _ := fs.AsNativeFileFS(d)
	f, err := native.OpenFile(ctx, "native.txt", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte("native-ok")); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	readBack, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || string(readBack) != "native-ok" {
		t.Fatalf("native read = (%q, %v)", readBack, err)
	}

	// Close makes subsequent operations fail.
	if err = d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = d.Stat(ctx, "merged/file.bin"); err == nil {
		t.Fatal("Stat after Close succeeded, want error")
	}
}

func TestLocalAbortMultipartWrongPathDoesNotAffectOwner(t *testing.T) {
	ctx := context.Background()
	d, err := local.New(local.Config{RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	up, _ := fs.AsMultipartUploader(d)
	id, err := up.InitMultipart(ctx, "real/file.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = up.UploadPart(ctx, "real/file.bin", id, 1, strings.NewReader("abc"), 3); err != nil {
		t.Fatal(err)
	}
	// 用错误路径调用 AbortMultipart 不应误删真实路径的分片任务
	if err = up.AbortMultipart(ctx, "other/file.bin", id); err != nil {
		t.Fatalf("AbortMultipart(wrong path): %v", err)
	}
	parts, err := up.ListParts(ctx, "real/file.bin", id)
	if err != nil || len(parts) != 1 {
		t.Fatalf("ListParts after wrong-path abort = (%+v, %v), want 1 part", parts, err)
	}
	if err = up.AbortMultipart(ctx, "real/file.bin", id); err != nil {
		t.Fatalf("AbortMultipart(real path): %v", err)
	}
}

func TestLocalListClipsBackingArray(t *testing.T) {
	ctx := context.Background()
	d, err := local.New(local.Config{RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	for i := range 20 {
		name := fmt.Sprintf("item_%02d.txt", i)
		if err = d.Put(ctx, name, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	res, err := d.List(ctx, "", fs.WithLimit(3))
	if err != nil {
		t.Fatal(err)
	}
	if !res.HasMore || len(res.Items) != 3 {
		t.Fatalf("unexpected ListResult: %+v", res)
	}
	if cap(res.Items) != 3 {
		t.Fatalf("List pinned backing array: cap=%d, want 3", cap(res.Items))
	}
}
