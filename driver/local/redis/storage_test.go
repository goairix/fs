package redis_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/goairix/fs"
	"github.com/goairix/fs/driver/local"
	multipartredis "github.com/goairix/fs/driver/local/redis"
	"github.com/redis/go-redis/v9"
)

func newClient(t *testing.T) *redis.Client {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestResumeLegacyManifest(t *testing.T) {
	ctx := t.Context()
	client := newClient(t)
	storage := multipartredis.New(client, "")
	root := t.TempDir()
	first := filepath.Join(root, "first.part")
	if err := os.WriteFile(first, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	const key = "fs:multipart:existing"
	const path = "reports/旧 & new.txt"
	legacy := fmt.Sprintf(`{"path":%q,"upload_id":"existing","parts":{"1":%q},"create_time":"2025-12-01T08:30:00Z"}`, path, first)
	if err := client.Set(ctx, key, legacy, 0).Err(); err != nil {
		t.Fatal(err)
	}
	filesystem, err := local.New(local.Config{RootPath: root, MultipartStorage: storage})
	if err != nil {
		t.Fatal(err)
	}
	uploader := filesystem.Uploader()
	uploads, err := uploader.ListMultipartUploads(ctx, fs.WithMultipartPrefix("reports/"))
	if err != nil || len(uploads) != 1 || uploads[0].UploadID != "existing" || uploads[0].Path != path || uploads[0].CreateTime.IsZero() {
		t.Fatalf("legacy listing: %+v, %v", uploads, err)
	}
	second, err := uploader.UploadPart(ctx, path, "existing", 2, strings.NewReader("two"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(second) })

	raw, err := client.Get(ctx, key).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	// Read the old field names independently of the SDK's struct tags.
	var old struct {
		Path       string            `json:"path"`
		ID         string            `json:"upload_id"`
		Parts      map[string]string `json:"parts"`
		CreateTime string            `json:"create_time"`
	}
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if old.Path != path || old.ID != "existing" || old.Parts["1"] != first || old.Parts["2"] != second || old.CreateTime == "" {
		t.Fatalf("old reader got %+v", old)
	}
	if ttl, err := client.TTL(ctx, key).Result(); err != nil || ttl != -1 {
		t.Fatalf("manifest TTL = %v, %v", ttl, err)
	}
	if err := uploader.CompleteMultipartUpload(ctx, path, "existing", []fs.MultipartPart{{PartNumber: 1}, {PartNumber: 2}}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(data) != "onetwo" {
		t.Fatalf("completed file = %q, %v", data, err)
	}
	if _, err := storage.Get("existing"); err != os.ErrNotExist {
		t.Fatalf("missing upload: got %v", err)
	}
	if err := storage.Delete("existing"); err != nil {
		t.Fatal(err)
	}
}

func TestListLiteralPrefixAndInvalidManifest(t *testing.T) {
	ctx := t.Context()
	client := newClient(t)
	const prefix = `tenant[*]?\`
	storage := multipartredis.New(client, prefix)
	if err := storage.Save(&local.MultipartUpload{UploadID: "ours"}); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "tenant*Xother", "invalid", 0).Err(); err != nil {
		t.Fatal(err)
	}
	got, err := storage.List()
	if err != nil || len(got) != 1 || got[0].UploadID != "ours" {
		t.Fatalf("literal prefix: %+v, %v", got, err)
	}
	if raw, err := client.Get(ctx, prefix+"ours").Result(); err != nil || raw == "" {
		t.Fatalf("literal key: %q, %v", raw, err)
	}
	if err := client.Set(ctx, prefix+"invalid", "{", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Get("invalid"); err == nil {
		t.Fatal("expected a decode error for the invalid manifest")
	}
	if got, err := storage.List(); err != nil || len(got) != 1 || got[0].UploadID != "ours" {
		t.Fatalf("list with invalid manifest: %+v, %v", got, err)
	}
}

type scanClient struct {
	redis.UniversalClient
	scan func(uint64) ([]string, uint64, error)
}

func (c scanClient) Scan(ctx context.Context, cursor uint64, match string, count int64) *redis.ScanCmd {
	cmd := redis.NewScanCmd(ctx, nil)
	keys, next, err := c.scan(cursor)
	cmd.SetVal(keys, next)
	cmd.SetErr(err)
	return cmd
}

func TestScanDuplicatesDeletionAndErrors(t *testing.T) {
	client := scanClient{UniversalClient: newClient(t)}
	scanErr := errors.New("scan failed")
	var pageErr error
	client.scan = func(cursor uint64) ([]string, uint64, error) {
		switch cursor {
		case 0:
			return []string{"p/live"}, 1, nil
		case 1:
			return nil, 2, nil
		case 2:
			return []string{"p/live", "p/deleted"}, 0, pageErr
		default:
			t.Fatalf("unexpected cursor %d", cursor)
			return nil, 0, nil
		}
	}
	storage := multipartredis.New(client, "p/")
	if err := storage.Save(&local.MultipartUpload{UploadID: "live"}); err != nil {
		t.Fatal(err)
	}
	if got, err := storage.List(); err != nil || len(got) != 1 || got[0].UploadID != "live" {
		t.Fatalf("paginated list: %+v, %v", got, err)
	}
	pageErr = scanErr
	if got, err := storage.List(); !errors.Is(err, scanErr) || got != nil {
		t.Fatalf("failed scan: %+v, %v", got, err)
	}
}

func TestListAcrossClusterPrimaries(t *testing.T) {
	first, second := miniredis.RunT(t), miniredis.RunT(t)
	client := redis.NewClusterClient(&redis.ClusterOptions{
		Addrs: []string{first.Addr(), second.Addr()},
		ClusterSlots: func(context.Context) ([]redis.ClusterSlot, error) {
			return []redis.ClusterSlot{
				{Start: 0, End: 8191, Nodes: []redis.ClusterNode{{Addr: first.Addr()}}},
				{Start: 8192, End: 16383, Nodes: []redis.ClusterNode{{Addr: second.Addr()}}},
			}, nil
		},
	})
	t.Cleanup(func() { _ = client.Close() })
	store := multipartredis.New(client, "mp:")
	const count = 32
	for i := range count {
		if err := store.Save(&local.MultipartUpload{UploadID: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(first.Keys()) == 0 || len(second.Keys()) == 0 {
		t.Fatal("expected uploads on both primaries")
	}
	got, err := store.List()
	if err != nil || len(got) != count {
		t.Fatalf("cluster list returned %d uploads, %v", len(got), err)
	}
}
