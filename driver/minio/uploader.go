package minio

import (
	"context"
	"io"

	"github.com/goairix/fs"
	"github.com/goairix/fs/internal/sizedreader"
	"github.com/minio/minio-go/v7"
)

// unknownSizePartSize bounds the per-part buffer minio-go allocates when the
// object size is unknown; without it minio-go sizes parts for a 5 TiB object
// (~550 MiB each). 16 MiB parts still allow objects up to ~156 GiB.
const unknownSizePartSize = 16 << 20

func (driver *minioFs) Uploader() fs.Uploader {
	return driver
}

func (driver *minioFs) Upload(ctx context.Context, path string, reader io.Reader, opts ...fs.Option) error {
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}
	size := int64(-1)
	if seeker, ok := reader.(io.Seeker); ok {
		cur, err := seeker.Seek(0, io.SeekCurrent)
		if err == nil {
			end, err := seeker.Seek(0, io.SeekEnd)
			if err == nil {
				if _, err = seeker.Seek(cur, io.SeekStart); err == nil {
					size = end - cur
				}
			}
		}
	}
	putOpts := buildPutObjectOptions(o.ContentType, o.ContentDisposition, o.Metadata)
	if size < 0 {
		putOpts.PartSize = unknownSizePartSize
	}
	_, err := driver.client.PutObject(ctx, driver.config.BucketName, driver.path(path), reader, size, putOpts)
	return err
}

func (driver *minioFs) InitMultipartUpload(ctx context.Context, path string, opts ...fs.Option) (string, error) {
	path = driver.path(path)
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}
	options := buildPutObjectOptions(o.ContentType, o.ContentDisposition, o.Metadata)
	uploadID, err := driver.core.NewMultipartUpload(ctx, driver.config.BucketName, path, options)
	if err != nil {
		return "", err
	}
	return uploadID, nil
}

func (driver *minioFs) UploadPart(ctx context.Context, path string, uploadID string, partNumber int, data io.Reader, opts ...fs.Option) (string, error) {
	path = driver.path(path)
	body, size, err := sizedreader.Resolve(data)
	if err != nil {
		return "", err
	}

	part, err := driver.core.PutObjectPart(ctx, driver.config.BucketName, path, uploadID, partNumber, body, size, minio.PutObjectPartOptions{})
	if err != nil {
		return "", err
	}

	return part.ETag, nil
}

func (driver *minioFs) CompleteMultipartUpload(ctx context.Context, path string, uploadID string, parts []fs.MultipartPart, opts ...fs.Option) error {
	path = driver.path(path)
	// 转换分片信息格式
	completeParts := make([]minio.CompletePart, len(parts))
	for i, part := range parts {
		completeParts[i] = minio.CompletePart{
			PartNumber: part.PartNumber,
			ETag:       part.ETag,
		}
	}

	_, err := driver.core.CompleteMultipartUpload(ctx, driver.config.BucketName, path, uploadID, completeParts, minio.PutObjectOptions{})
	return err
}

func (driver *minioFs) AbortMultipartUpload(ctx context.Context, path string, uploadID string, opts ...fs.Option) error {
	path = driver.path(path)
	return driver.core.AbortMultipartUpload(ctx, driver.config.BucketName, path, uploadID)
}

func (driver *minioFs) ListMultipartUploads(ctx context.Context, opts ...fs.Option) ([]fs.MultipartUploadInfo, error) {
	var options fs.Options
	for _, opt := range opts {
		opt(&options)
	}
	prefix := options.MultipartPrefix
	if prefix != "" {
		prefix = driver.path(prefix)
	}
	var uploads []fs.MultipartUploadInfo
	for multipart := range driver.client.ListIncompleteUploads(ctx, driver.config.BucketName, prefix, true) {
		if multipart.Err != nil {
			return nil, multipart.Err
		}
		uploads = append(uploads, fs.MultipartUploadInfo{
			UploadID:   multipart.UploadID,
			Path:       multipart.Key,
			CreateTime: multipart.Initiated,
		})
	}
	return uploads, nil
}

func (driver *minioFs) ListUploadedParts(ctx context.Context, path string, uploadID string, opts ...fs.Option) ([]fs.MultipartPart, error) {
	path = driver.path(path)

	var parts []fs.MultipartPart

	// 初始化参数
	partNumberMarker := 0
	maxParts := 1000 // 每次获取的最大分片数

	for {
		// 获取分片列表
		result, err := driver.core.ListObjectParts(ctx, driver.config.BucketName, path, uploadID, partNumberMarker, maxParts)
		if err != nil {
			return nil, err
		}

		// 添加分片信息
		for _, part := range result.ObjectParts {
			parts = append(parts, fs.MultipartPart{
				PartNumber: part.PartNumber,
				ETag:       part.ETag,
				Size:       part.Size,
			})
		}

		// 如果所有分片都已获取，退出循环
		if !result.IsTruncated {
			break
		}

		// 更新partNumberMarker，继续获取下一批分片
		partNumberMarker = result.NextPartNumberMarker
	}

	return parts, nil
}
