package local

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/goairix/fs/v2"
)

// PartState 描述本地驱动中单个已上传分片的元数据。
type PartState struct {
	File string `json:"file"` // 相对于 TempDir 的文件名（不暴露服务器绝对路径）
	ETag string `json:"etag"` // 分片内容十六进制 MD5
	Size int64  `json:"size"`
}

// MultipartState 描述一次本地分片上传的持久化状态。
type MultipartState struct {
	Path       string            `json:"path"`        // 逻辑路径（不含 SubPath）
	UploadID   string            `json:"upload_id"`   // 上传任务 ID
	Parts      map[int]PartState `json:"parts"`       // partNumber -> PartState
	CreateTime time.Time         `json:"create_time"` // 创建时间
}

// MultipartStorage 本地驱动分片状态存储器接口（调用方可自行对接 Redis/数据库等）。
type MultipartStorage interface {
	Save(ctx context.Context, upload *MultipartState) error
	Get(ctx context.Context, uploadID string) (*MultipartState, error) // 不存在时应返回 fs.ErrNotFound
	Delete(ctx context.Context, uploadID string) error
	List(ctx context.Context) ([]*MultipartState, error)
}

// FileMultipartStorage 基于本地文件的默认原子分片状态存储实现。
type FileMultipartStorage struct {
	storageDir string
}

// NewFileMultipartStorage 创建文件状态存储器，若目录不存在则自动创建。
func NewFileMultipartStorage(storageDir string) (*FileMultipartStorage, error) {
	if storageDir == "" {
		return nil, fmt.Errorf("local: empty multipart storage directory: %w", fs.ErrInvalidArgument)
	}
	if err := os.MkdirAll(storageDir, 0755); err != nil {
		return nil, err
	}
	return &FileMultipartStorage{storageDir: storageDir}, nil
}

func (s *FileMultipartStorage) filePath(uploadID string) (string, error) {
	if uploadID == "" || strings.ContainsAny(uploadID, `/\`) || strings.Contains(uploadID, "..") || strings.ContainsRune(uploadID, 0) {
		return "", fmt.Errorf("local: invalid upload ID %q: %w", uploadID, fs.ErrInvalidArgument)
	}
	return filepath.Join(s.storageDir, uploadID+".json"), nil
}

func (s *FileMultipartStorage) Save(ctx context.Context, upload *MultipartState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if upload == nil {
		return fmt.Errorf("local: nil multipart state: %w", fs.ErrInvalidArgument)
	}
	target, err := s.filePath(upload.UploadID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(upload)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.storageDir, ".state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err = tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err = os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func (s *FileMultipartStorage) Get(ctx context.Context, uploadID string) (*MultipartState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target, err := s.filePath(uploadID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("local: upload %q: %w", uploadID, fs.ErrNotFound)
		}
		return nil, err
	}
	var state MultipartState
	if err = json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

func (s *FileMultipartStorage) Delete(ctx context.Context, uploadID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target, err := s.filePath(uploadID)
	if err != nil {
		return err
	}
	if err = os.Remove(target); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *FileMultipartStorage) List(ctx context.Context) ([]*MultipartState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.storageDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var uploads []*MultipartState
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if state, gerr := s.Get(ctx, id); gerr == nil {
			uploads = append(uploads, state)
		}
	}
	return uploads, nil
}
