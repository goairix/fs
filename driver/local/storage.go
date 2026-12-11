package local

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MultipartStorage 本地文件驱动分片上传状态存储器
type MultipartStorage interface {
	// Save 保存分片上传状态
	Save(upload *MultipartUpload) error
	// Get 获取分片上传状态
	Get(uploadID string) (*MultipartUpload, error)
	// Delete 删除分片上传状态
	Delete(uploadID string) error
	// List 列出所有未完成的分片上传
	List() ([]*MultipartUpload, error)
}

// FileMultipartStorage 文件系统实现的状态存储
type FileMultipartStorage struct {
	storageDir string // 状态文件存储目录
}

func NewFileMultipartStorage(storageDir string) (*FileMultipartStorage, error) {
	if err := os.MkdirAll(storageDir, 0755); err != nil {
		return nil, err
	}
	return &FileMultipartStorage{storageDir: storageDir}, nil
}

func (s *FileMultipartStorage) getFilePath(uploadID string) (string, error) {
	if uploadID == "" || strings.ContainsAny(uploadID, `/\`) || strings.Contains(uploadID, "..") {
		return "", fmt.Errorf("invalid upload ID %q", uploadID)
	}
	return filepath.Join(s.storageDir, uploadID+".json"), nil
}

func (s *FileMultipartStorage) Save(upload *MultipartUpload) error {
	if upload == nil {
		return fmt.Errorf("missing multipart upload")
	}
	target, err := s.getFilePath(upload.UploadID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(*upload)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.storageDir, ".multipart-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func (s *FileMultipartStorage) Get(uploadID string) (*MultipartUpload, error) {
	target, err := s.getFilePath(uploadID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("upload ID not found")
		}
		return nil, err
	}

	upload := &MultipartUpload{}
	if err := json.Unmarshal(data, upload); err != nil {
		return nil, err
	}
	return upload, nil
}

func (s *FileMultipartStorage) Delete(uploadID string) error {
	target, err := s.getFilePath(uploadID)
	if err != nil {
		return err
	}
	return os.Remove(target)
}

func (s *FileMultipartStorage) List() ([]*MultipartUpload, error) {
	files, err := os.ReadDir(s.storageDir)
	if err != nil {
		return nil, err
	}

	var uploads []*MultipartUpload
	for _, file := range files {
		if !file.IsDir() && strings.HasSuffix(file.Name(), ".json") {
			uploadID := strings.TrimSuffix(file.Name(), ".json")
			if upload, err := s.Get(uploadID); err == nil {
				uploads = append(uploads, upload)
			}
		}
	}
	return uploads, nil
}
