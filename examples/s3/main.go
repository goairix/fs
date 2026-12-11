package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/goairix/fs/driver/s3/v2"
	"github.com/goairix/fs/v2"
)

func main() {
	ctx := context.Background()
	drv, err := s3.New(s3.Config{
		Region:          os.Getenv("S3_REGION"),
		Endpoint:        os.Getenv("S3_ENDPOINT"),
		AccessKeyID:     os.Getenv("S3_ACCESS_KEY"),
		SecretAccessKey: os.Getenv("S3_SECRET_KEY"),
		BucketName:      os.Getenv("S3_BUCKET"),
		SubPath:         "examples",
		UsePathStyle:    os.Getenv("S3_PATH_STYLE") == "1",
		AccessMode:      fs.Private,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = drv.Close() }()

	if err := fs.Upload(ctx, drv, "hello.txt", strings.NewReader("hello s3 v2"),
		fs.WithContentType("text/plain"),
		fs.WithMetadata(fs.Metadata{"env": "example"}),
	); err != nil {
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
