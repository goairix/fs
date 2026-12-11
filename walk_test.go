package fs_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/memfs"
)

func TestIterListWalkAndDetectMIME(t *testing.T) {
	ctx := context.Background()
	m := memfs.New()
	for i := 1; i <= 7; i++ {
		name := fmt.Sprintf("dir/file-%02d.txt", i)
		if err := m.Put(ctx, name, strings.NewReader("hello text"), fs.WithContentType("text/plain")); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Put(ctx, "dir/sub/nested.json", strings.NewReader(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}

	// Paginate across 3+ pages with Limit=2.
	var paths []string
	for item, err := range fs.IterList(ctx, m, "dir", fs.WithLimit(2), fs.WithRecursive(true)) {
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, item.Path)
	}
	if len(paths) != 8 {
		t.Fatalf("IterList got %d items (%v), want 8", len(paths), paths)
	}

	// Early break stops iterating cleanly.
	count := 0
	for _, err := range fs.IterList(ctx, m, "dir", fs.WithLimit(2), fs.WithRecursive(true)) {
		if err != nil {
			t.Fatal(err)
		}
		count++
		if count == 3 {
			break
		}
	}
	if count != 3 {
		t.Fatalf("early break count = %d, want 3", count)
	}

	// Walk visits all files recursively.
	var walked []string
	if err := fs.Walk(ctx, m, "dir", func(info fs.ObjectInfo) error {
		walked = append(walked, info.Path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(walked) != 8 {
		t.Fatalf("Walk got %d items (%v), want 8", len(walked), walked)
	}

	// DetectMIME uses Stat().ContentType when concrete, and sniffs when octet-stream.
	ct, err := fs.DetectMIME(ctx, m, "dir/file-01.txt")
	if err != nil || ct != "text/plain" {
		t.Fatalf("DetectMIME(file-01.txt) = (%q, %v), want text/plain", ct, err)
	}
	if err = m.Put(ctx, "dir/noext", strings.NewReader("plain text content"), fs.WithContentType("application/octet-stream")); err != nil {
		t.Fatal(err)
	}
	ct, err = fs.DetectMIME(ctx, m, "dir/noext")
	if err != nil || !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("DetectMIME(noext) = (%q, %v), want text/plain*", ct, err)
	}
}
