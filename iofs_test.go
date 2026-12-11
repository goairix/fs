package fs_test

import (
	"context"
	"strings"
	"testing"
	stdtest "testing/fstest"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/memfs"
)

func TestToIOFSConformance(t *testing.T) {
	ctx := context.Background()
	m := memfs.New()
	files := map[string]string{
		"hello.txt":     "hello world",
		"dir/a.txt":     "file a",
		"dir/sub/b.txt": "file b",
		"empty.txt":     "",
	}
	for p, content := range files {
		if err := m.Put(ctx, p, strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}

	iofsAdapter := fs.ToIOFS(ctx, m)
	if err := stdtest.TestFS(iofsAdapter, "hello.txt", "dir/a.txt", "dir/sub/b.txt", "empty.txt"); err != nil {
		t.Fatalf("testing/fstest.TestFS failed: %v", err)
	}
}
