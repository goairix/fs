package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/driver/local"
)

func main() {
	ctx := context.Background()
	root, err := os.MkdirTemp("", "fs-v2-local-*")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(root) }()

	drv, err := local.New(local.Config{
		RootPath: root,
		SubPath:  "demo",
		BaseURL:  "https://files.example.com",
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = drv.Close() }()

	// 1. 基本写入与读取
	if err := drv.Put(ctx, "hello.txt", strings.NewReader("hello fs v2"), fs.WithContentType("text/plain")); err != nil {
		log.Fatal(err)
	}
	rc, err := drv.Get(ctx, "hello.txt")
	if err != nil {
		log.Fatal(err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Get hello.txt: %q\n", string(data))

	// 2. 流式写入（OpenWriter）
	w := fs.OpenWriter(ctx, drv, "stream/log.txt", fs.WithContentType("text/plain"))
	if _, err := io.WriteString(w, "line1\nline2\n"); err != nil {
		log.Fatal(err)
	}
	if err := w.Close(); err != nil {
		log.Fatal(err)
	}

	// 3. 分页遍历
	for entry, err := range fs.IterList(ctx, drv, "", fs.WithRecursive(true)) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("Entry: path=%s size=%d dir=%v\n", entry.Path, entry.Size, entry.IsDir)
	}

	// 4. 可选能力：URLResolver（仅当配置了 BaseURL 时实现）
	if resolver, ok := fs.AsURLResolver(drv); ok {
		u, err := resolver.URL(ctx, "hello.txt")
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("URL: %s\n", u)
	}
}
