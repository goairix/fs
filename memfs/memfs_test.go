package memfs_test

import (
	"context"
	"strings"
	"testing"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/memfs"
)

func TestMemFSSubPathAndCapabilities(t *testing.T) {
	ctx := context.Background()
	m := memfs.New(memfs.WithSubPath("/tenant/a/"), memfs.WithBaseURL("https://cdn.example.com/bucket"))
	defer func() { _ = m.Close() }()

	if err := m.Put(ctx, "docs/hello.txt", strings.NewReader("hi"), fs.WithMetadata(fs.Metadata{"Author": "bob"})); err != nil {
		t.Fatal(err)
	}
	info, err := m.Stat(ctx, "docs/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if info.Path != "docs/hello.txt" || info.Metadata["author"] != "bob" {
		t.Fatalf("unexpected info: %+v", info)
	}

	resolver, ok := fs.AsURLResolver(m)
	if !ok {
		t.Fatal("memfs must implement URLResolver")
	}
	u, err := resolver.URL(ctx, "docs/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := resolver.ParsePath(u)
	if err != nil || parsed != "docs/hello.txt" {
		t.Fatalf("ParsePath(%q) = (%q, %v), want docs/hello.txt", u, parsed, err)
	}
}
