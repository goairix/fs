package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/goairix/fs/driver/alioss/v2"
	"github.com/goairix/fs/v2"
)

func main() {
	ctx := context.Background()
	drv, err := alioss.New(alioss.Config{
		Region:          os.Getenv("ALIOSS_REGION"), // 必填，例如 "cn-hangzhou"
		Endpoint:        os.Getenv("ALIOSS_ENDPOINT"),
		AccessKeyID:     os.Getenv("ALIOSS_ACCESS_KEY"),
		SecretAccessKey: os.Getenv("ALIOSS_SECRET_KEY"),
		BucketName:      os.Getenv("ALIOSS_BUCKET"),
		SubPath:         "examples",
		AccessMode:      fs.Private,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = drv.Close() }()

	if err := fs.Upload(ctx, drv, "hello.txt", strings.NewReader("hello alioss v2")); err != nil {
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
