// Package redis stores local multipart upload manifests in Redis.
package redis

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"

	"github.com/goairix/fs/driver/local"
	goredis "github.com/redis/go-redis/v9"
)

// Storage implements local.MultipartStorage with a caller-owned Redis client.
type Storage struct {
	client goredis.Cmdable
	prefix string
}

// New uses prefix verbatim. An empty prefix selects "fs:multipart:".
func New(client goredis.Cmdable, prefix string) *Storage {
	if prefix == "" {
		prefix = "fs:multipart:"
	}
	return &Storage{client: client, prefix: prefix}
}

func (s *Storage) Save(upload *local.MultipartUpload) error {
	if upload == nil {
		return errors.New("redis: missing multipart upload")
	}
	data, err := json.Marshal(upload)
	if err != nil {
		return err
	}
	return s.client.Set(context.Background(), s.prefix+upload.UploadID, data, 0).Err()
}

func (s *Storage) Get(uploadID string) (*local.MultipartUpload, error) {
	data, err := s.client.Get(context.Background(), s.prefix+uploadID).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	var upload local.MultipartUpload
	if err := json.Unmarshal(data, &upload); err != nil {
		return nil, err
	}
	return &upload, nil
}

func (s *Storage) Delete(uploadID string) error {
	return s.client.Del(context.Background(), s.prefix+uploadID).Err()
}

var escapeGlob = strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`, "]", `\]`)

func (s *Storage) List() ([]*local.MultipartUpload, error) {
	ctx := context.Background()
	pattern := escapeGlob.Replace(s.prefix) + "*"
	ids := make(map[string]struct{})
	var mu sync.Mutex // ForEachMaster and ForEachShard visit nodes concurrently.
	scan := func(client goredis.Cmdable) error {
		var cursor uint64
		for {
			keys, next, err := client.Scan(ctx, cursor, pattern, 128).Result()
			if err != nil {
				return err
			}
			mu.Lock()
			for _, key := range keys {
				ids[strings.TrimPrefix(key, s.prefix)] = struct{}{}
			}
			mu.Unlock()
			if next == 0 {
				return nil
			}
			cursor = next
		}
	}
	scanNode := func(_ context.Context, node *goredis.Client) error { return scan(node) }
	var err error
	switch client := s.client.(type) {
	case *goredis.ClusterClient:
		err = client.ForEachMaster(ctx, scanNode)
	case *goredis.Ring:
		err = client.ForEachShard(ctx, scanNode)
	default:
		err = scan(client)
	}
	if err != nil {
		return nil, err
	}

	var uploads []*local.MultipartUpload
	for id := range ids {
		upload, err := s.Get(id)
		// Keep other uploads visible if a manifest was removed or cannot be read.
		if err == nil {
			uploads = append(uploads, upload)
		}
	}
	return uploads, nil
}
