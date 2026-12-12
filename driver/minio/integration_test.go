package minio_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/goairix/fs/driver/minio/v2"
	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/fstest"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func TestMinIOIntegration(t *testing.T) {
	if os.Getenv("FS_IT_MINIO") != "1" {
		t.Skip("set FS_IT_MINIO=1 to run Docker MinIO integration tests")
	}

	endpoint := envOr("FS_IT_MINIO_ENDPOINT", "http://127.0.0.1:9000")
	ak := envOr("FS_IT_MINIO_ACCESS_KEY", "minioadmin")
	sk := envOr("FS_IT_MINIO_SECRET_KEY", "minioadmin")
	bucket := envOr("FS_IT_MINIO_BUCKET", fmt.Sprintf("fs-v2-minio-%d", time.Now().UnixNano()))

	if _, err := minio.New(minio.Config{
		Endpoint:        endpoint,
		AccessKeyID:     ak,
		SecretAccessKey: sk,
		BucketName:      bucket,
		Location:        "us-east-1",
		EnsureBucket:    true,
	}); err != nil {
		t.Fatal(err)
	}

	runPrefix := fmt.Sprintf("fs-v2-it-%d", time.Now().UnixNano())
	counter := 0
	newScoped := func(t *testing.T, sub string) fs.FS {
		t.Helper()
		counter++
		prefix := fmt.Sprintf("%s/case-%d", runPrefix, counter)
		if sub != "" {
			prefix = prefix + "/" + sub
		}
		drv, err := minio.New(minio.Config{
			Endpoint:        endpoint,
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			BucketName:      bucket,
			Location:        "us-east-1",
			SubPath:         prefix,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = drv.Close() })
		return drv
	}

	fstest.Run(
		t,
		func(t *testing.T) fs.FS { return newScoped(t, "") },
		fstest.WithMinPartSize(fs.MinPartSize),
		fstest.WithExactMultipartPrefix(),
		fstest.WithLivePostPolicyUpload(),
		fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
			return newScoped(t, subPath)
		}),
	)
}
