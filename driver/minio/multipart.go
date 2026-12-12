package minio

import (
	"bytes"
	"context"
	"io"
	"sort"
	"strings"

	"github.com/goairix/fs/v2"
	"github.com/minio/minio-go/v7"
)

var _ fs.MultipartUploader = (*Driver)(nil)

func (d *Driver) InitMultipart(ctx context.Context, p string, opts ...fs.MultipartInitOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := d.checkOpen("init_multipart", p); err != nil {
		return "", err
	}
	o := fs.ApplyMultipartInitOptions(opts...)
	meta, err := fs.ValidateMetadata(o.Metadata)
	if err != nil {
		return "", fs.WrapPathError("init_multipart", p, err)
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return "", fs.WrapPathError("init_multipart", p, err)
	}
	logical, _ := d.scope.FromBackend(key)
	if logical == "" {
		return "", fs.WrapPathError("init_multipart", p, fs.ErrInvalidPath)
	}

	putOpts := minio.PutObjectOptions{
		ContentType:        fs.InferContentType(logical, o.ContentType),
		ContentDisposition: o.ContentDisposition,
		CacheControl:       o.CacheControl,
		UserMetadata:       meta,
		StorageClass:       toMinIOStorageClass(o.StorageClass),
	}
	uploadID, err := d.core.NewMultipartUpload(ctx, d.config.BucketName, key, putOpts)
	if err != nil {
		return "", mapError("init_multipart", p, err)
	}
	return uploadID, nil
}

func (d *Driver) UploadPart(ctx context.Context, p, uploadID string, partNumber int, r io.Reader, size int64) (fs.MultipartPart, error) {
	if err := ctx.Err(); err != nil {
		return fs.MultipartPart{}, err
	}
	if err := d.checkOpen("upload_part", p); err != nil {
		return fs.MultipartPart{}, err
	}
	if partNumber < 1 || partNumber > fs.MaxMultipartParts || size < 0 {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, fs.ErrInvalidArgument)
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, err)
	}
	body := r
	if body == nil || size == 0 {
		body = bytes.NewReader(nil)
	}

	part, err := d.core.PutObjectPart(ctx, d.config.BucketName, key, uploadID, partNumber, body, size, minio.PutObjectPartOptions{})
	if err != nil {
		return fs.MultipartPart{}, mapError("upload_part", p, err)
	}
	return fs.MultipartPart{
		PartNumber: partNumber,
		ETag:       strings.Trim(part.ETag, `"`),
		Size:       size,
	}, nil
}

func (d *Driver) CompleteMultipart(ctx context.Context, p, uploadID string, parts []fs.MultipartPart) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("complete_multipart", p); err != nil {
		return err
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("complete_multipart", p, err)
	}
	completeParts := make([]minio.CompletePart, len(parts))
	for i, part := range parts {
		completeParts[i] = minio.CompletePart{
			PartNumber: part.PartNumber,
			ETag:       part.ETag,
		}
	}
	_, err = d.core.CompleteMultipartUpload(ctx, d.config.BucketName, key, uploadID, completeParts, minio.PutObjectOptions{})
	return mapError("complete_multipart", p, err)
}

func (d *Driver) AbortMultipart(ctx context.Context, p, uploadID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("abort_multipart", p); err != nil {
		return err
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("abort_multipart", p, err)
	}
	return mapError("abort_multipart", p, d.core.AbortMultipartUpload(ctx, d.config.BucketName, key, uploadID))
}

// ListMultiparts 列举进行中的分片上传任务。
//
// 注意：MinIO 服务端按完整对象路径哈希定位 Erasure Set，设计上不支持目录前缀或跨 Erasure Set
// 全桶扫描未完成分片；单盘较新版本可通过空前缀内存缓存回退，但多盘/分布式或早期版本 MinIO 仅保证
// 传入精确对象逻辑路径（如 fs.WithPrefix("dir/file.bin")）可稳定返回结果。
func (d *Driver) ListMultiparts(ctx context.Context, opts ...fs.MultipartListOption) ([]fs.MultipartUpload, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("list_multiparts", ""); err != nil {
		return nil, err
	}
	o := fs.ApplyMultipartListOptions(opts...)
	var backendPrefix string
	if o.Prefix != "" {
		cleanPrefix, err := fs.CleanPath(o.Prefix)
		if err != nil {
			return nil, fs.WrapPathError("list_multiparts", o.Prefix, err)
		}
		if strings.HasSuffix(o.Prefix, "/") && cleanPrefix != "" {
			backendPrefix, err = d.scope.ToBackendPrefix(cleanPrefix)
		} else {
			backendPrefix, err = d.scope.ToBackend(cleanPrefix)
		}
		if err != nil {
			return nil, fs.WrapPathError("list_multiparts", o.Prefix, err)
		}
	} else {
		var err error
		backendPrefix, err = d.scope.ToBackendPrefix("")
		if err != nil {
			return nil, fs.WrapPathError("list_multiparts", "", err)
		}
	}

	listWithPrefix := func(queryPrefix string) ([]fs.MultipartUpload, error) {
		listCtx, cancel := context.WithCancel(ctx)
		ch := d.client.ListIncompleteUploads(listCtx, d.config.BucketName, queryPrefix, true)
		defer func() {
			cancel()
			for range ch {
			}
		}()

		items := make([]fs.MultipartUpload, 0)
		for mp := range ch {
			if mp.Err != nil {
				return nil, mapError("list_multiparts", o.Prefix, mp.Err)
			}
			if backendPrefix != "" && !strings.HasPrefix(mp.Key, backendPrefix) {
				continue
			}
			logical, ok := d.scope.FromBackend(mp.Key)
			if !ok {
				continue
			}
			items = append(items, fs.MultipartUpload{
				UploadID:   mp.UploadID,
				Path:       logical,
				CreateTime: mp.Initiated,
			})
		}
		return items, nil
	}

	uploads, err := listWithPrefix(backendPrefix)
	if err != nil {
		return nil, err
	}
	// MinIO 服务端对非空 prefix 仅做精确完整对象名匹配，目录前缀会返回空；
	// 此时回退无前缀查询（命中服务端内存缓存）并在客户端按 backendPrefix 精确过滤。
	if len(uploads) == 0 && backendPrefix != "" {
		uploads, err = listWithPrefix("")
		if err != nil {
			return nil, err
		}
	}

	sort.Slice(uploads, func(i, j int) bool {
		if uploads[i].Path != uploads[j].Path {
			return uploads[i].Path < uploads[j].Path
		}
		return uploads[i].UploadID < uploads[j].UploadID
	})
	return uploads, nil
}

func (d *Driver) ListParts(ctx context.Context, p, uploadID string) ([]fs.MultipartPart, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("list_parts", p); err != nil {
		return nil, err
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return nil, fs.WrapPathError("list_parts", p, err)
	}

	parts := make([]fs.MultipartPart, 0)
	marker := 0
	for {
		res, err := d.core.ListObjectParts(ctx, d.config.BucketName, key, uploadID, marker, 1000)
		if err != nil {
			return nil, mapError("list_parts", p, err)
		}
		for _, part := range res.ObjectParts {
			parts = append(parts, fs.MultipartPart{
				PartNumber: part.PartNumber,
				ETag:       strings.Trim(part.ETag, `"`),
				Size:       part.Size,
			})
		}
		if !res.IsTruncated || res.NextPartNumberMarker <= marker {
			return parts, nil
		}
		marker = res.NextPartNumberMarker
	}
}
