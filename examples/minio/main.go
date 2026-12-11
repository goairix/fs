package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/goairix/fs/driver/minio/v2"
	"github.com/goairix/fs/v2"
)

func main() {
	ctx := context.Background()
	drv, err := minio.New(minio.Config{
		Endpoint:        os.Getenv("MINIO_ENDPOINT"),
		AccessKeyID:     os.Getenv("MINIO_ACCESS_KEY"),
		SecretAccessKey: os.Getenv("MINIO_SECRET_KEY"),
		BucketName:      os.Getenv("MINIO_BUCKET"),
		UseSSL:          os.Getenv("MINIO_SSL") == "1",
		SubPath:         "examples",
		AccessMode:      fs.Private,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = drv.Close() }()

	if err := drv.Put(ctx, "hello.txt", strings.NewReader("hello minio v2")); err != nil {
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
		signed, err := signer.SignPutURL(ctx, "upload.bin", fs.WithExpires(5*time.Minute))
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("Signed PUT URL: %s\n", signed)
	}
}
