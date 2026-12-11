package txcos_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/goairix/fs/driver/txcos/v2"
	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/fstest"
)

func TestTXCOSIntegration(t *testing.T) {
	bucketURL := os.Getenv("FS_IT_TXCOS_BUCKET_URL")
	sid := os.Getenv("FS_IT_TXCOS_SECRET_ID")
	sk := os.Getenv("FS_IT_TXCOS_SECRET_KEY")
	if bucketURL == "" || sid == "" || sk == "" {
		t.Skip("FS_IT_TXCOS_* env vars not set")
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
		d, err := txcos.New(txcos.Config{
			BucketURL: bucketURL,
			SecretID:  sid,
			SecretKey: sk,
			SubPath:   prefix,
		})
		if err != nil {
			t.Fatalf("txcos.New failed: %v", err)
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
