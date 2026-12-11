package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/goairix/fs/driver/txcos/v2"
	"github.com/goairix/fs/v2"
)

func main() {
	ctx := context.Background()
	drv, err := txcos.New(txcos.Config{
		BucketURL:  os.Getenv("TXCOS_BUCKET_URL"),
		SecretID:   os.Getenv("TXCOS_SECRET_ID"),
		SecretKey:  os.Getenv("TXCOS_SECRET_KEY"),
		SubPath:    "examples",
		AccessMode: fs.Private,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = drv.Close() }()

	if err := drv.Put(ctx, "hello.txt", strings.NewReader("hello txcos v2")); err != nil {
		log.Fatal(err)
	}

	rc, err := drv.Get(ctx, "hello.txt")
	if err != nil {
		log.Fatal(err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	fmt.Printf("Read: %q\n", string(body))

	if signer, ok := fs.AsURLSigner(drv); ok {
		signed, err := signer.SignGetURL(ctx, "hello.txt", fs.WithExpires(10*time.Minute))
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("Signed GET URL: %s\n", signed)
	}
}
