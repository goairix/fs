package alioss_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/goairix/fs/driver/alioss/v2"
	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/fstest"
)

func TestAliOSSIntegration(t *testing.T) {
	bucket := os.Getenv("FS_IT_ALIOSS_BUCKET")
	region := os.Getenv("FS_IT_ALIOSS_REGION")
	ak := os.Getenv("FS_IT_ALIOSS_AK")
	sk := os.Getenv("FS_IT_ALIOSS_SK")
	if bucket == "" || region == "" || ak == "" || sk == "" {
		t.Skip("FS_IT_ALIOSS_* env vars not set")
	}
	endpoint := os.Getenv("FS_IT_ALIOSS_ENDPOINT")
	runPrefix := fmt.Sprintf("fs-v2-it-%d", time.Now().UnixNano())

	counter := 0
	newScoped := func(t *testing.T, subPath string) fs.FS {
		t.Helper()
		counter++
		prefix := fmt.Sprintf("%s/case-%d", runPrefix, counter)
		if subPath != "" {
			prefix = prefix + "/" + subPath
		}
		d, err := alioss.New(alioss.Config{
			Region:          region,
			Endpoint:        endpoint,
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			BucketName:      bucket,
			SubPath:         prefix,
		})
		if err != nil {
			t.Fatalf("alioss.New failed: %v", err)
		}
		t.Cleanup(func() { _ = d.Close() })
		return d
	}

	fstest.Run(
		t,
		func(t *testing.T) fs.FS { return newScoped(t, "") },
		fstest.WithMinPartSize(100<<10), // AliOSS 最小分片 100 KiB
		fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
			return newScoped(t, subPath)
		}),
	)
}
