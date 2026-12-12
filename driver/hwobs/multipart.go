package hwobs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/goairix/fs/v2"
	"github.com/huaweicloud/huaweicloud-sdk-go-obs/obs"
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

	input := &obs.InitiateMultipartUploadInput{}
	input.Bucket = d.config.BucketName
	input.Key = key
	input.ContentType = fs.InferContentType(logical, o.ContentType)
	if o.ContentDisposition != "" {
		input.ContentDisposition = o.ContentDisposition
	}
	if o.CacheControl != "" {
		input.CacheControl = o.CacheControl
	}
	if len(meta) > 0 {
		input.Metadata = meta
	}
	if o.StorageClass != "" {
		input.StorageClass = toHWOBSStorageClass(o.StorageClass)
	}

	out, err := d.client.InitiateMultipartUpload(input)
	if err != nil {
		return "", mapError("init_multipart", p, err)
	}
	if out == nil {
		return "", fs.WrapPathError("init_multipart", p, fmt.Errorf("hwobs: empty initiate multipart response"))
	}
	return out.UploadId, nil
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
	if size == 0 || body == nil {
		body = bytes.NewReader(nil)
	}

	out, err := d.client.UploadPart(&obs.UploadPartInput{
		Bucket:     d.config.BucketName,
		Key:        key,
		UploadId:   uploadID,
		PartNumber: partNumber,
		Body:       body,
		PartSize:   size,
	})
	if err != nil {
		return fs.MultipartPart{}, mapError("upload_part", p, err)
	}
	var etag string
	if out != nil {
		etag = strings.Trim(out.ETag, `"`)
	}
	return fs.MultipartPart{
		PartNumber: partNumber,
		ETag:       etag,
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
	completed := make([]obs.Part, len(parts))
	for i, part := range parts {
		completed[i] = obs.Part{
			PartNumber: part.PartNumber,
			ETag:       quoteETag(part.ETag),
		}
	}
	_, err = d.client.CompleteMultipartUpload(&obs.CompleteMultipartUploadInput{
		Bucket:   d.config.BucketName,
		Key:      key,
		UploadId: uploadID,
		Parts:    completed,
	})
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
	_, err = d.client.AbortMultipartUpload(&obs.AbortMultipartUploadInput{
		Bucket:   d.config.BucketName,
		Key:      key,
		UploadId: uploadID,
	})
	return mapError("abort_multipart", p, err)
}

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

	input := &obs.ListMultipartUploadsInput{
		Bucket: d.config.BucketName,
		Prefix: backendPrefix,
	}

	uploads := make([]fs.MultipartUpload, 0)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out, err := d.client.ListMultipartUploads(input)
		if err != nil {
			return nil, mapError("list_multiparts", o.Prefix, err)
		}
		if out == nil {
			break
		}
		for _, u := range out.Uploads {
			logical, ok := d.scope.FromBackend(u.Key)
			if !ok {
				continue
			}
			uploads = append(uploads, fs.MultipartUpload{
				UploadID:   u.UploadId,
				Path:       logical,
				CreateTime: u.Initiated,
			})
		}
		if !out.IsTruncated {
			break
		}
		input.KeyMarker = out.NextKeyMarker
		input.UploadIdMarker = out.NextUploadIdMarker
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

	input := &obs.ListPartsInput{
		Bucket:   d.config.BucketName,
		Key:      key,
		UploadId: uploadID,
	}
	parts := make([]fs.MultipartPart, 0)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out, err := d.client.ListParts(input)
		if err != nil {
			return nil, mapError("list_parts", p, err)
		}
		if out == nil {
			break
		}
		for _, part := range out.Parts {
			parts = append(parts, fs.MultipartPart{
				PartNumber: part.PartNumber,
				ETag:       strings.Trim(part.ETag, `"`),
				Size:       part.Size,
			})
		}
		if !out.IsTruncated {
			break
		}
		input.PartNumberMarker = out.NextPartNumberMarker
	}
	return parts, nil
}

// copyMultipart 使用 CopyPart 处理超过单次 CopyObject 上限（5 GiB）的对象拷贝或元数据替换。
func (d *Driver) copyMultipart(ctx context.Context, op, logicalPath, srcKey, dstKey string, totalSize int64, ct, cd, cc string, meta fs.Metadata) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	partSize := fs.ComputePartSize(defaultCopyPartSize, totalSize)
	initInput := &obs.InitiateMultipartUploadInput{}
	initInput.Bucket = d.config.BucketName
	initInput.Key = dstKey
	if ct != "" {
		initInput.ContentType = ct
	}
	if cd != "" {
		initInput.ContentDisposition = cd
	}
	if cc != "" {
		initInput.CacheControl = cc
	}
	if len(meta) > 0 {
		initInput.Metadata = meta
	}

	initOut, err := d.client.InitiateMultipartUpload(initInput)
	if err != nil {
		return mapError(op, logicalPath, err)
	}
	if initOut == nil {
		return fs.WrapPathError(op, logicalPath, fmt.Errorf("hwobs: empty initiate multipart response"))
	}
	uploadID := initOut.UploadId
	abort := func() {
		_, _ = d.client.AbortMultipartUpload(&obs.AbortMultipartUploadInput{
			Bucket:   d.config.BucketName,
			Key:      dstKey,
			UploadId: uploadID,
		})
	}

	var completed []obs.Part
	partNum := 1
	for offset := int64(0); offset < totalSize; offset += partSize {
		if cerr := ctx.Err(); cerr != nil {
			abort()
			return cerr
		}
		end := offset + partSize - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		cpInput := &obs.CopyPartInput{
			Bucket:           d.config.BucketName,
			Key:              dstKey,
			UploadId:         uploadID,
			PartNumber:       partNum,
			CopySourceBucket: d.config.BucketName,
			CopySourceKey:    srcKey,
		}
		var (
			res  *obs.CopyPartOutput
			cerr error
		)
		if end > offset {
			cpInput.CopySourceRangeStart = offset
			cpInput.CopySourceRangeEnd = end
			res, cerr = d.client.CopyPart(cpInput)
		} else {
			// OBS SDK 的 CopyPartInput.trans 仅在 End > Start 时写 Range 头，单字节末片通过自定义头传递
			res, cerr = d.client.CopyPart(cpInput, obs.WithCustomHeader("x-obs-copy-source-range", fmt.Sprintf("bytes=%d-%d", offset, end)))
		}
		if cerr != nil {
			abort()
			return mapError(op, logicalPath, cerr)
		}
		var etag string
		if res != nil {
			etag = quoteETag(res.ETag)
		}
		completed = append(completed, obs.Part{
			PartNumber: partNum,
			ETag:       etag,
		})
		partNum++
	}

	if cerr := ctx.Err(); cerr != nil {
		abort()
		return cerr
	}
	if _, err = d.client.CompleteMultipartUpload(&obs.CompleteMultipartUploadInput{
		Bucket:   d.config.BucketName,
		Key:      dstKey,
		UploadId: uploadID,
		Parts:    completed,
	}); err != nil {
		abort()
		return mapError(op, logicalPath, err)
	}
	return nil
}

func quoteETag(etag string) string {
	trimmed := strings.Trim(etag, `"`)
	if trimmed == "" {
		return ""
	}
	return `"` + trimmed + `"`
}
