package local

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/goairix/fs"
	"github.com/google/uuid"
)

type MultipartUpload struct {
	Path       string         `json:"path"`
	UploadID   string         `json:"upload_id"`
	Parts      map[int]string `json:"parts"` // partNumber -> tempFilePath
	CreateTime string         `json:"create_time"`
}

func (driver *localFs) Uploader() fs.Uploader {
	return driver
}

func (driver *localFs) Upload(ctx context.Context, path string, reader io.Reader, opts ...fs.Option) error {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return err
	}

	// 创建目标目录
	if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
		return err
	}

	file, err := driver.Create(ctx, path, opts...)
	if err != nil {
		return err
	}

	_, err = io.Copy(file, reader)
	if err != nil {
		_ = file.Close()
		return err
	}

	return file.Close()
}

func (driver *localFs) InitMultipartUpload(ctx context.Context, path string, opts ...fs.Option) (string, error) {
	if _, err := driver.resolvePath(path); err != nil {
		return "", err
	}
	uploadID := uuid.New().String()
	upload := &MultipartUpload{
		Path:       path,
		UploadID:   uploadID,
		Parts:      make(map[int]string),
		CreateTime: time.Now().UTC().Format(time.RFC3339),
	}
	driver.mu.Lock()
	err := driver.multipartStorage.Save(upload)
	driver.mu.Unlock()
	if err != nil {
		return "", err
	}
	return uploadID, nil
}

func (driver *localFs) UploadPart(ctx context.Context, path string, uploadID string, partNumber int, data io.Reader, opts ...fs.Option) (string, error) {
	if _, err := driver.resolvePath(path); err != nil {
		return "", err
	}

	// 先校验 uploadID 是否存在，避免无效写入临时文件
	driver.mu.Lock()
	_, err := driver.multipartStorage.Get(uploadID)
	driver.mu.Unlock()
	if err != nil {
		return "", err
	}

	// 创建临时文件存储分片（磁盘 I/O 不持有锁，允许分片并发写入）
	tempFile, err := os.CreateTemp("", fmt.Sprintf("part-%d-*", partNumber))
	if err != nil {
		return "", err
	}
	tempName := tempFile.Name()

	if _, err := io.Copy(tempFile, data); err != nil {
		_ = tempFile.Close()
		_ = os.Remove(tempName)
		return "", err
	}
	if err := tempFile.Close(); err != nil {
		_ = os.Remove(tempName)
		return "", err
	}

	driver.mu.Lock()
	upload, err := driver.multipartStorage.Get(uploadID)
	if err != nil {
		driver.mu.Unlock()
		_ = os.Remove(tempName)
		return "", err
	}
	if upload.Parts == nil {
		upload.Parts = make(map[int]string)
	}
	oldTemp := upload.Parts[partNumber]
	upload.Parts[partNumber] = tempName
	if upload.CreateTime == "" {
		upload.CreateTime = time.Now().UTC().Format(time.RFC3339)
	}
	if err := driver.multipartStorage.Save(upload); err != nil {
		driver.mu.Unlock()
		_ = os.Remove(tempName)
		return "", err
	}
	driver.mu.Unlock()

	if oldTemp != "" && oldTemp != tempName {
		_ = os.Remove(oldTemp)
	}
	return tempName, nil
}

func (driver *localFs) CompleteMultipartUpload(ctx context.Context, path string, uploadID string, parts []fs.MultipartPart, opts ...fs.Option) error {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return err
	}

	options := &fs.Options{}
	for _, opt := range opts {
		opt(options)
	}
	perm := os.FileMode(0644)
	if options.Metadata != nil {
		if m, ok := options.Metadata["mode"].(os.FileMode); ok {
			perm = m
		}
	}

	// 短暂持锁读取分片快照，避免合并大文件 I/O 期间阻塞其他分片上传
	driver.mu.Lock()
	upload, err := driver.multipartStorage.Get(uploadID)
	if err != nil {
		driver.mu.Unlock()
		return err
	}
	orderedPaths := make([]string, len(parts))
	for i, part := range parts {
		tempPath, ok := upload.Parts[part.PartNumber]
		if !ok {
			driver.mu.Unlock()
			return fmt.Errorf("part %d not found", part.PartNumber)
		}
		orderedPaths[i] = tempPath
	}
	allTempPaths := make([]string, 0, len(upload.Parts))
	for _, tempPath := range upload.Parts {
		allTempPaths = append(allTempPaths, tempPath)
	}
	driver.mu.Unlock()

	// 预先校验所有分片文件存在，避免创建半成品目标文件
	for _, tempPath := range orderedPaths {
		if _, err := os.Stat(tempPath); err != nil {
			return err
		}
	}

	// 创建目标目录
	if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
		return err
	}

	// 先合并到同目录临时文件，成功后再原子替换目标文件
	stagingFile, err := os.CreateTemp(filepath.Dir(fullPath), ".complete-*")
	if err != nil {
		return err
	}
	stagingName := stagingFile.Name()
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.Remove(stagingName)
		}
	}()

	for _, tempPath := range orderedPaths {
		tempFile, err := os.Open(tempPath)
		if err != nil {
			_ = stagingFile.Close()
			return err
		}
		if _, err := io.Copy(stagingFile, tempFile); err != nil {
			_ = tempFile.Close()
			_ = stagingFile.Close()
			return err
		}
		_ = tempFile.Close()
	}

	if err := stagingFile.Close(); err != nil {
		return err
	}
	if err := os.Chmod(stagingName, perm); err != nil {
		return err
	}

	if err := os.Rename(stagingName, fullPath); err != nil {
		return err
	}
	cleanupStaging = false

	// 合并成功后清理分片临时文件及状态记录
	driver.mu.Lock()
	if latest, err := driver.multipartStorage.Get(uploadID); err == nil {
		for _, tempPath := range latest.Parts {
			_ = os.Remove(tempPath)
		}
	}
	_ = driver.multipartStorage.Delete(uploadID)
	driver.mu.Unlock()

	for _, tempPath := range allTempPaths {
		_ = os.Remove(tempPath)
	}

	return nil
}

func (driver *localFs) AbortMultipartUpload(ctx context.Context, path string, uploadID string, opts ...fs.Option) error {
	driver.mu.Lock()
	defer driver.mu.Unlock()

	upload, err := driver.multipartStorage.Get(uploadID)
	if err != nil {
		return nil
	}

	// 删除所有临时文件
	for _, tempPath := range upload.Parts {
		_ = os.Remove(tempPath)
	}

	return driver.multipartStorage.Delete(uploadID)
}

func (driver *localFs) ListMultipartUploads(ctx context.Context, opts ...fs.Option) ([]fs.MultipartUploadInfo, error) {
	var options fs.Options
	for _, opt := range opts {
		opt(&options)
	}
	uploads, err := driver.multipartStorage.List()
	if err != nil {
		return nil, err
	}

	result := make([]fs.MultipartUploadInfo, 0, len(uploads))
	for _, upload := range uploads {
		if !strings.HasPrefix(upload.Path, options.MultipartPrefix) {
			continue
		}
		createTime, _ := time.Parse(time.RFC3339, upload.CreateTime)
		result = append(result, fs.MultipartUploadInfo{
			UploadID:   upload.UploadID,
			Path:       upload.Path,
			CreateTime: createTime,
		})
	}
	return result, nil
}

func (driver *localFs) ListUploadedParts(ctx context.Context, path string, uploadID string, opts ...fs.Option) ([]fs.MultipartPart, error) {
	driver.mu.Lock()
	upload, err := driver.multipartStorage.Get(uploadID)
	driver.mu.Unlock()
	if err != nil {
		return nil, err
	}

	partNumbers := make([]int, 0, len(upload.Parts))
	for partNumber := range upload.Parts {
		partNumbers = append(partNumbers, partNumber)
	}
	sort.Ints(partNumbers)

	parts := make([]fs.MultipartPart, 0, len(partNumbers))
	for _, partNumber := range partNumbers {
		partPath := upload.Parts[partNumber]
		info, err := os.Stat(partPath)
		if err != nil {
			continue
		}
		parts = append(parts, fs.MultipartPart{
			PartNumber: partNumber,
			ETag:       partPath,
			Size:       info.Size(),
		})
	}
	return parts, nil
}
