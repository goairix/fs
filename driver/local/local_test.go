package local

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/goairix/fs"
)

func TestNewReturnsStorageError(t *testing.T) {
	fileAsRoot := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileAsRoot, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{RootPath: fileAsRoot}); err == nil {
		t.Fatal("expected error when RootPath is a regular file")
	}
	if _, err := New(Config{RootPath: t.TempDir(), SubPath: "../outside"}); err == nil {
		t.Fatal("expected error when SubPath escapes RootPath")
	}
}

func TestLocalBasicOperationsAndSubPath(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	driver, err := New(Config{RootPath: root, SubPath: "/tenant/"})
	if err != nil {
		t.Fatal(err)
	}

	if err := driver.MakeDir(ctx, "docs", 0755); err != nil {
		t.Fatal(err)
	}
	w, err := driver.Create(ctx, "docs/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hello world")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify file lives under root/tenant/docs/hello.txt
	if _, err := os.Stat(filepath.Join(root, "tenant", "docs", "hello.txt")); err != nil {
		t.Fatalf("expected file under SubPath: %v", err)
	}

	// Small text file MIME detection must use actual bytes read, not zero-padded 512 bytes.
	mimeType, err := driver.GetMimeType(ctx, "docs/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(mimeType, "text/plain") {
		t.Fatalf("GetMimeType = %q, want text/plain*", mimeType)
	}

	// Copy / Move / Dir ops
	if err := driver.Copy(ctx, "docs/hello.txt", "docs/copy.txt"); err != nil {
		t.Fatal(err)
	}
	if err := driver.CopyDir(ctx, "docs", "docs_bak"); err != nil {
		t.Fatal(err)
	}
	if err := driver.RenameDir(ctx, "docs_bak", "docs_renamed"); err != nil {
		t.Fatal(err)
	}
	entries, err := driver.List(ctx, "docs_renamed")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("List len = %d, want 2", len(entries))
	}
}

func TestLocalPathTraversalRejected(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	outsideFile := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0644); err != nil {
		t.Fatal(err)
	}

	driver, err := New(Config{RootPath: root, SubPath: "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.MakeDir(ctx, "", 0755); err != nil {
		t.Fatal(err)
	}

	escapes := []string{"../secret.txt", "a/../../secret.txt", "../outside"}
	for _, p := range escapes {
		if _, err := driver.Open(ctx, p); err == nil {
			t.Errorf("Open(%q) succeeded, want error", p)
		}
		if _, err := driver.Create(ctx, p); err == nil {
			t.Errorf("Create(%q) succeeded, want error", p)
		}
		if err := driver.Remove(ctx, p); err == nil {
			t.Errorf("Remove(%q) succeeded, want error", p)
		}
		if err := driver.Uploader().Upload(ctx, p, strings.NewReader("x")); err == nil {
			t.Errorf("Upload(%q) succeeded, want error", p)
		}
		if _, err := driver.Uploader().InitMultipartUpload(ctx, p); err == nil {
			t.Errorf("InitMultipartUpload(%q) succeeded, want error", p)
		}
	}

	// Ensure outside file was untouched.
	data, err := os.ReadFile(outsideFile)
	if err != nil || string(data) != "top-secret" {
		t.Fatalf("outside file modified or missing: data=%q err=%v", data, err)
	}
}

func TestLocalMultipartConcurrentAndResume(t *testing.T) {
	ctx := context.Background()
	driver, err := New(Config{RootPath: t.TempDir(), SubPath: "tenant"})
	if err != nil {
		t.Fatal(err)
	}
	uploader := driver.Uploader()

	uploadID, err := uploader.InitMultipartUpload(ctx, "uploads/archive.bin")
	if err != nil {
		t.Fatal(err)
	}

	uploads, err := uploader.ListMultipartUploads(ctx, fs.WithMultipartPrefix("uploads/"))
	if err != nil || len(uploads) != 1 {
		t.Fatalf("ListMultipartUploads = %v, err=%v", uploads, err)
	}
	if uploads[0].CreateTime.IsZero() {
		t.Fatal("CreateTime should be set on InitMultipartUpload")
	}

	const totalParts = 8
	var wg sync.WaitGroup
	etags := make([]string, totalParts)
	errs := make([]error, totalParts)

	for i := 1; i <= totalParts; i++ {
		wg.Add(1)
		go func(partNum int) {
			defer wg.Done()
			payload := fmt.Sprintf("part-%02d|", partNum)
			etag, err := uploader.UploadPart(ctx, "uploads/archive.bin", uploadID, partNum, strings.NewReader(payload))
			etags[partNum-1] = etag
			errs[partNum-1] = err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("part %d failed: %v", i+1, err)
		}
	}

	// ListUploadedParts must not panic and must return all parts sorted 1..totalParts.
	listed, err := uploader.ListUploadedParts(ctx, "uploads/archive.bin", uploadID)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != totalParts {
		t.Fatalf("len(listed) = %d, want %d", len(listed), totalParts)
	}
	for i, part := range listed {
		wantNum := i + 1
		if part.PartNumber != wantNum {
			t.Fatalf("listed[%d].PartNumber = %d, want %d", i, part.PartNumber, wantNum)
		}
		if part.Size != int64(len(fmt.Sprintf("part-%02d|", wantNum))) {
			t.Fatalf("listed[%d].Size = %d", i, part.Size)
		}
		if part.ETag == "" {
			t.Fatalf("listed[%d].ETag is empty", i)
		}
	}

	// Failed CompleteMultipartUpload must preserve upload state for retry.
	badParts := append([]fs.MultipartPart{}, listed...)
	badParts = append(badParts, fs.MultipartPart{PartNumber: 99, ETag: "missing"})
	if err := uploader.CompleteMultipartUpload(ctx, "uploads/archive.bin", uploadID, badParts); err == nil {
		t.Fatal("expected error for missing part 99")
	}

	// Retry with valid parts should succeed and preserve 0644 permissions (not 0600).
	if err := uploader.CompleteMultipartUpload(ctx, "uploads/archive.bin", uploadID, listed); err != nil {
		t.Fatalf("retry CompleteMultipartUpload failed: %v", err)
	}
	statInfo, err := driver.Stat(ctx, "uploads/archive.bin")
	if err != nil {
		t.Fatal(err)
	}
	if statInfo.Mode().Perm() != 0644 {
		t.Fatalf("completed file mode = %o, want 0644", statInfo.Mode().Perm())
	}

	r, err := driver.Open(ctx, "uploads/archive.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}

	var want bytes.Buffer
	for i := 1; i <= totalParts; i++ {
		fmt.Fprintf(&want, "part-%02d|", i)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("merged content = %q, want %q", got, want.String())
	}

	// Upload record and temp files must be cleaned up.
	remaining, err := uploader.ListMultipartUploads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("remaining uploads = %v, want empty", remaining)
	}
	for _, etag := range etags {
		if _, err := os.Stat(etag); !os.IsNotExist(err) {
			t.Errorf("temp part file %s still exists", etag)
		}
	}
}

func TestLocalMultipartAbortCleansTempFiles(t *testing.T) {
	ctx := context.Background()
	driver, err := New(Config{RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	uploader := driver.Uploader()

	uploadID, err := uploader.InitMultipartUpload(ctx, "cancel.bin")
	if err != nil {
		t.Fatal(err)
	}
	tempPath, err := uploader.UploadPart(ctx, "cancel.bin", uploadID, 1, strings.NewReader("abc"))
	if err != nil {
		t.Fatal(err)
	}
	if err := uploader.AbortMultipartUpload(ctx, "cancel.bin", uploadID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
		t.Fatalf("temp file %s still exists after abort", tempPath)
	}
}

func TestFileMultipartStorageRejectsInvalidUploadID(t *testing.T) {
	storage, err := NewFileMultipartStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.Save(&MultipartUpload{UploadID: "../escape"}); err == nil {
		t.Fatal("expected error for invalid upload ID")
	}
	if _, err := storage.Get("../escape"); err == nil {
		t.Fatal("expected error for invalid upload ID")
	}
}
