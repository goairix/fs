package alioss

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/goairix/fs/v2"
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

	req := &oss.InitiateMultipartUploadRequest{
		Bucket:      oss.Ptr(d.config.BucketName),
		Key:         oss.Ptr(key),
		ContentType: oss.Ptr(fs.InferContentType(logical, o.ContentType)),
	}
	if o.ContentDisposition != "" {
		req.ContentDisposition = oss.Ptr(o.ContentDisposition)
	}
	if o.CacheControl != "" {
		req.CacheControl = oss.Ptr(o.CacheControl)
	}
	if len(meta) > 0 {
		req.Metadata = meta
	}
	if o.StorageClass != "" {
		req.StorageClass = toAliOSSStorageClass(o.StorageClass)
	}

	out, err := d.client.InitiateMultipartUpload(ctx, req)
	if err != nil {
		return "", mapError("init_multipart", p, err)
	}
	if out == nil {
		return "", fs.WrapPathError("init_multipart", p, fmt.Errorf("alioss: empty initiate multipart response"))
	}
	return oss.ToString(out.UploadId), nil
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

	out, err := d.client.UploadPart(ctx, &oss.UploadPartRequest{
		Bucket:        oss.Ptr(d.config.BucketName),
		Key:           oss.Ptr(key),
		UploadId:      oss.Ptr(uploadID),
		PartNumber:    int32(partNumber),
		Body:          body,
		ContentLength: oss.Ptr(size),
	})
	if err != nil {
		return fs.MultipartPart{}, mapError("upload_part", p, err)
	}
	var etag string
	if out != nil {
		etag = strings.Trim(oss.ToString(out.ETag), `"`)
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
	completed := make([]oss.UploadPart, len(parts))
	for i, part := range parts {
		completed[i] = oss.UploadPart{
			PartNumber: int32(part.PartNumber),
			ETag:       oss.Ptr(quoteETag(part.ETag)),
		}
	}
	_, err = d.client.CompleteMultipartUpload(ctx, &oss.CompleteMultipartUploadRequest{
		Bucket:   oss.Ptr(d.config.BucketName),
		Key:      oss.Ptr(key),
		UploadId: oss.Ptr(uploadID),
		CompleteMultipartUpload: &oss.CompleteMultipartUpload{
			Parts: completed,
		},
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
	_, err = d.client.AbortMultipartUpload(ctx, &oss.AbortMultipartUploadRequest{
		Bucket:   oss.Ptr(d.config.BucketName),
		Key:      oss.Ptr(key),
		UploadId: oss.Ptr(uploadID),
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

	req := &oss.ListMultipartUploadsRequest{
		Bucket: oss.Ptr(d.config.BucketName),
	}
	if backendPrefix != "" {
		req.Prefix = oss.Ptr(backendPrefix)
	}

	uploads := make([]fs.MultipartUpload, 0)
	for {
		out, err := d.client.ListMultipartUploads(ctx, req)
		if err != nil {
			return nil, mapError("list_multiparts", o.Prefix, err)
		}
		if out == nil {
			break
		}
		for _, u := range out.Uploads {
			logical, ok := d.scope.FromBackend(oss.ToString(u.Key))
			if !ok {
				continue
			}
			uploads = append(uploads, fs.MultipartUpload{
				UploadID:   oss.ToString(u.UploadId),
				Path:       logical,
				CreateTime: oss.ToTime(u.Initiated),
			})
		}
		if !out.IsTruncated {
			break
		}
		req.KeyMarker = out.NextKeyMarker
		req.UploadIdMarker = out.NextUploadIdMarker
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

	paginator := d.client.NewListPartsPaginator(&oss.ListPartsRequest{
		Bucket:   oss.Ptr(d.config.BucketName),
		Key:      oss.Ptr(key),
		UploadId: oss.Ptr(uploadID),
	})
	parts := make([]fs.MultipartPart, 0)
	for paginator.HasNext() {
		out, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, mapError("list_parts", p, err)
		}
		if out == nil {
			continue
		}
		for _, part := range out.Parts {
			parts = append(parts, fs.MultipartPart{
				PartNumber: int(part.PartNumber),
				ETag:       strings.Trim(oss.ToString(part.ETag), `"`),
				Size:       part.Size,
			})
		}
	}
	return parts, nil
}

// copyMultipart 使用 UploadPartCopy 处理超过单次 CopyObject 上限（1 GiB）的对象拷贝或元数据替换。
func (d *Driver) copyMultipart(ctx context.Context, op, logicalPath, srcKey, dstKey string, totalSize int64, ct, cd, cc string, meta fs.Metadata) error {
	partSize := fs.ComputePartSize(defaultCopyPartSize, totalSize)
	initReq := &oss.InitiateMultipartUploadRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(dstKey),
	}
	if ct != "" {
		initReq.ContentType = oss.Ptr(ct)
	}
	if cd != "" {
		initReq.ContentDisposition = oss.Ptr(cd)
	}
	if cc != "" {
		initReq.CacheControl = oss.Ptr(cc)
	}
	if len(meta) > 0 {
		initReq.Metadata = meta
	}

	initOut, err := d.client.InitiateMultipartUpload(ctx, initReq)
	if err != nil {
		return mapError(op, logicalPath, err)
	}
	if initOut == nil {
		return fs.WrapPathError(op, logicalPath, fmt.Errorf("alioss: empty initiate multipart response"))
	}
	uploadID := oss.ToString(initOut.UploadId)
	abort := func() {
		_, _ = d.client.AbortMultipartUpload(context.WithoutCancel(ctx), &oss.AbortMultipartUploadRequest{
			Bucket:   oss.Ptr(d.config.BucketName),
			Key:      oss.Ptr(dstKey),
			UploadId: oss.Ptr(uploadID),
		})
	}

	var completed []oss.UploadPart
	partNum := int32(1)
	for offset := int64(0); offset < totalSize; offset += partSize {
		end := offset + partSize - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		res, cerr := d.client.UploadPartCopy(ctx, &oss.UploadPartCopyRequest{
			Bucket:       oss.Ptr(d.config.BucketName),
			Key:          oss.Ptr(dstKey),
			UploadId:     oss.Ptr(uploadID),
			PartNumber:   partNum,
			SourceBucket: oss.Ptr(d.config.BucketName),
			SourceKey:    oss.Ptr(srcKey),
			Range:        oss.Ptr(fmt.Sprintf("bytes=%d-%d", offset, end)),
		})
		if cerr != nil {
			abort()
			return mapError(op, logicalPath, cerr)
		}
		var etag string
		if res != nil {
			etag = quoteETag(oss.ToString(res.ETag))
		}
		completed = append(completed, oss.UploadPart{
			PartNumber: partNum,
			ETag:       oss.Ptr(etag),
		})
		partNum++
	}

	if _, err = d.client.CompleteMultipartUpload(ctx, &oss.CompleteMultipartUploadRequest{
		Bucket:   oss.Ptr(d.config.BucketName),
		Key:      oss.Ptr(dstKey),
		UploadId: oss.Ptr(uploadID),
		CompleteMultipartUpload: &oss.CompleteMultipartUpload{
			Parts: completed,
		},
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
