package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/goairix/fs/driver/hwobs/v2"
	"github.com/goairix/fs/v2"
)

func main() {
	ctx := context.Background()
	drv, err := hwobs.New(hwobs.Config{
		Endpoint:        os.Getenv("HWOBS_ENDPOINT"),
		AccessKeyID:     os.Getenv("HWOBS_ACCESS_KEY"),
		SecretAccessKey: os.Getenv("HWOBS_SECRET_KEY"),
		BucketName:      os.Getenv("HWOBS_BUCKET"),
		SubPath:         "examples",
		AccessMode:      fs.Private,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = drv.Close() }()

	if err := drv.Put(ctx, "hello.txt", strings.NewReader("hello hwobs v2")); err != nil {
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
