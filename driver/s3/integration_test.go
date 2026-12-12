package s3_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/goairix/fs/driver/s3/v2"
	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/fstest"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func ensureBucket(t *testing.T, drv *s3.Driver, bucket string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := drv.Client().CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: &bucket})
	if err != nil {
		// Bucket may already exist; verify with HeadBucket.
		if _, herr := drv.Client().HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: &bucket}); herr != nil {
			t.Fatalf("ensureBucket %q failed: create=%v head=%v", bucket, err, herr)
		}
	}
}

func TestS3MinIOIntegration(t *testing.T) {
	if os.Getenv("FS_IT_MINIO") != "1" {
		t.Skip("set FS_IT_MINIO=1 to run Docker MinIO integration tests")
	}

	endpoint := envOr("FS_IT_MINIO_ENDPOINT", "http://127.0.0.1:9000")
	ak := envOr("FS_IT_MINIO_ACCESS_KEY", "minioadmin")
	sk := envOr("FS_IT_MINIO_SECRET_KEY", "minioadmin")
	bucket := envOr("FS_IT_MINIO_BUCKET", fmt.Sprintf("fs-v2-s3-%d", time.Now().UnixNano()))

	bootstrap, err := s3.New(s3.Config{
		Region:          "us-east-1",
		Endpoint:        endpoint,
		AccessKeyID:     ak,
		SecretAccessKey: sk,
		BucketName:      bucket,
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ensureBucket(t, bootstrap, bucket)

	runPrefix := fmt.Sprintf("fs-v2-it-%d", time.Now().UnixNano())
	counter := 0
	newScoped := func(t *testing.T, sub string) fs.FS {
		t.Helper()
		counter++
		prefix := fmt.Sprintf("%s/case-%d", runPrefix, counter)
		if sub != "" {
			prefix = prefix + "/" + sub
		}
		drv, derr := s3.New(s3.Config{
			Region:          "us-east-1",
			Endpoint:        endpoint,
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			BucketName:      bucket,
			SubPath:         prefix,
			UsePathStyle:    true,
		})
		if derr != nil {
			t.Fatal(derr)
		}
		t.Cleanup(func() {
			_ = drv.Close()
		})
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

func TestS3RealCloudIntegration(t *testing.T) {
	bucket := os.Getenv("FS_IT_S3_BUCKET")
	if bucket == "" {
		t.Skip("set FS_IT_S3_BUCKET (and FS_IT_S3_REGION/ACCESS_KEY/SECRET_KEY) to run real S3 integration tests")
	}

	region := envOr("FS_IT_S3_REGION", "us-east-1")
	endpoint := os.Getenv("FS_IT_S3_ENDPOINT")
	ak := os.Getenv("FS_IT_S3_ACCESS_KEY")
	sk := os.Getenv("FS_IT_S3_SECRET_KEY")
	usePathStyle := os.Getenv("FS_IT_S3_PATH_STYLE") == "1"
	runPrefix := fmt.Sprintf("fs-v2-it-%d", time.Now().UnixNano())

	counter := 0
	newScoped := func(t *testing.T, sub string) fs.FS {
		t.Helper()
		counter++
		prefix := fmt.Sprintf("%s/case-%d", runPrefix, counter)
		if sub != "" {
			prefix = prefix + "/" + sub
		}
		drv, derr := s3.New(s3.Config{
			Region:          region,
			Endpoint:        endpoint,
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			BucketName:      bucket,
			SubPath:         prefix,
			UsePathStyle:    usePathStyle,
		})
		if derr != nil {
			t.Fatal(derr)
		}
		t.Cleanup(func() { _ = drv.Close() })
		return drv
	}

	fstest.Run(
		t,
		func(t *testing.T) fs.FS { return newScoped(t, "") },
		fstest.WithMinPartSize(fs.MinPartSize),
		fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
			return newScoped(t, subPath)
		}),
	)
}
