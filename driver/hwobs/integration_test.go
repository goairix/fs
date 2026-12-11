package hwobs_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/goairix/fs/driver/hwobs/v2"
	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/fstest"
)

func TestHWOBSIntegration(t *testing.T) {
	bucket := os.Getenv("FS_IT_HWOBS_BUCKET")
	endpoint := os.Getenv("FS_IT_HWOBS_ENDPOINT")
	ak := os.Getenv("FS_IT_HWOBS_AK")
	sk := os.Getenv("FS_IT_HWOBS_SK")
	if bucket == "" || endpoint == "" || ak == "" || sk == "" {
		t.Skip("FS_IT_HWOBS_* env vars not set")
	}
	runPrefix := fmt.Sprintf("fs-v2-it-%d", time.Now().UnixNano())

	counter := 0
	newScoped := func(t *testing.T, subPath string) fs.FS {
		t.Helper()
		counter++
		prefix := fmt.Sprintf("%s/case-%d", runPrefix, counter)
		if subPath != "" {
			prefix = prefix + "/" + subPath
		}
		d, err := hwobs.New(hwobs.Config{
			Endpoint:        endpoint,
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			BucketName:      bucket,
			SubPath:         prefix,
		})
		if err != nil {
			t.Fatalf("hwobs.New failed: %v", err)
		}
		t.Cleanup(func() { _ = d.Close() })
		return d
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
