package fs_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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

	// 验证对接 net/http FileServer 支持 HTTP 206 Range 请求
	srv := httptest.NewServer(http.FileServer(http.FS(iofsAdapter)))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/hello.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=6-10")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP Range GET failed: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusPartialContent || string(body) != "world" {
		t.Fatalf("HTTP Range = (%d, %q), want (206, %q)", resp.StatusCode, string(body), "world")
	}
}
