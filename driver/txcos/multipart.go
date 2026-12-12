package txcos

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/goairix/fs/v2"
	"github.com/tencentyun/cos-go-sdk-v5"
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

	hdrOpt := &cos.ObjectPutHeaderOptions{
		ContentType:        fs.InferContentType(logical, o.ContentType),
		ContentDisposition: o.ContentDisposition,
		CacheControl:       o.CacheControl,
		XCosMetaXXX:        buildCOSMetaHeader(meta),
		XCosStorageClass:   toTXCOSStorageClass(o.StorageClass),
	}
	res, resp, err := d.client.Object.InitiateMultipartUpload(ctx, key, &cos.InitiateMultipartUploadOptions{
		ObjectPutHeaderOptions: hdrOpt,
	})
	closeResponse(resp)
	if err != nil {
		return "", mapError("init_multipart", p, err)
	}
	if res == nil {
		return "", fs.WrapPathError("init_multipart", p, fmt.Errorf("txcos: empty initiate multipart response"))
	}
	return res.UploadID, nil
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
	var extraHeader *http.Header
	// COS SDK 对 0 字节的 io.SectionReader 等实现存在长度判断问题，统一替换为 bytes.NewReader(nil)
	if size == 0 || body == nil {
		body = bytes.NewReader(nil)
		extraHeader = &http.Header{"Content-Length": {"0"}}
	}

	resp, err := d.client.Object.UploadPart(ctx, key, uploadID, partNumber, body, &cos.ObjectUploadPartOptions{
		ContentLength: size,
		XOptionHeader: extraHeader,
	})
	closeResponse(resp)
	if err != nil {
		return fs.MultipartPart{}, mapError("upload_part", p, err)
	}
	var etag string
	if resp != nil && resp.Response != nil {
		etag = strings.Trim(resp.Header.Get("ETag"), `"`)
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
	completed := make([]cos.Object, len(parts))
	for i, part := range parts {
		completed[i] = cos.Object{
			PartNumber: part.PartNumber,
			ETag:       quoteETag(part.ETag),
		}
	}
	_, resp, err := d.client.Object.CompleteMultipartUpload(ctx, key, uploadID, &cos.CompleteMultipartUploadOptions{
		Parts: completed,
	})
	closeResponse(resp)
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
	resp, err := d.client.Object.AbortMultipartUpload(ctx, key, uploadID)
	closeResponse(resp)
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

	opt := &cos.ListMultipartUploadsOptions{
		Prefix: backendPrefix,
	}

	uploads := make([]fs.MultipartUpload, 0)
	for {
		res, resp, err := d.client.Bucket.ListMultipartUploads(ctx, opt)
		closeResponse(resp)
		if err != nil {
			return nil, mapError("list_multiparts", o.Prefix, err)
		}
		if res == nil {
			break
		}
		for _, u := range res.Uploads {
			logical, ok := d.scope.FromBackend(u.Key)
			if !ok {
				continue
			}
			uploads = append(uploads, fs.MultipartUpload{
				UploadID:   u.UploadID,
				Path:       logical,
				CreateTime: parseTime(u.Initiated),
			})
		}
		if !res.IsTruncated {
			break
		}
		opt.KeyMarker = res.NextKeyMarker
		opt.UploadIDMarker = res.NextUploadIDMarker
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

	opt := &cos.ObjectListPartsOptions{}
	parts := make([]fs.MultipartPart, 0)
	for {
		res, resp, err := d.client.Object.ListParts(ctx, key, uploadID, opt)
		closeResponse(resp)
		if err != nil {
			return nil, mapError("list_parts", p, err)
		}
		if res == nil {
			break
		}
		for _, part := range res.Parts {
			parts = append(parts, fs.MultipartPart{
				PartNumber: part.PartNumber,
				ETag:       strings.Trim(part.ETag, `"`),
				Size:       part.Size,
			})
		}
		if !res.IsTruncated {
			break
		}
		opt.PartNumberMarker = res.NextPartNumberMarker
	}
	return parts, nil
}

// copyMultipart 使用 CopyPart 处理超过单次 Copy 上限（5 GiB）的对象拷贝或元数据替换。
func (d *Driver) copyMultipart(ctx context.Context, op, logicalPath, srcKey, dstKey string, totalSize int64, ct, cd, cc string, meta fs.Metadata) error {
	partSize := fs.ComputePartSize(defaultCopyPartSize, totalSize)
	hdrOpt := &cos.ObjectPutHeaderOptions{
		ContentType:        ct,
		ContentDisposition: cd,
		CacheControl:       cc,
		XCosMetaXXX:        buildCOSMetaHeader(meta),
	}
	initRes, initResp, err := d.client.Object.InitiateMultipartUpload(ctx, dstKey, &cos.InitiateMultipartUploadOptions{
		ObjectPutHeaderOptions: hdrOpt,
	})
	closeResponse(initResp)
	if err != nil {
		return mapError(op, logicalPath, err)
	}
	if initRes == nil {
		return fs.WrapPathError(op, logicalPath, fmt.Errorf("txcos: empty initiate multipart response"))
	}
	uploadID := initRes.UploadID
	abort := func() {
		resp, _ := d.client.Object.AbortMultipartUpload(context.WithoutCancel(ctx), dstKey, uploadID)
		closeResponse(resp)
	}

	srcURL := d.copySource(srcKey)
	var completed []cos.Object
	partNum := 1
	for offset := int64(0); offset < totalSize; offset += partSize {
		end := offset + partSize - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		res, resp, cerr := d.client.Object.CopyPart(ctx, dstKey, uploadID, partNum, srcURL, &cos.ObjectCopyPartOptions{
			XCosCopySource:      srcURL,
			XCosCopySourceRange: fmt.Sprintf("bytes=%d-%d", offset, end),
		})
		closeResponse(resp)
		if cerr != nil {
			abort()
			return mapError(op, logicalPath, cerr)
		}
		var etag string
		if res != nil {
			etag = quoteETag(res.ETag)
		}
		completed = append(completed, cos.Object{
			PartNumber: partNum,
			ETag:       etag,
		})
		partNum++
	}

	_, compResp, err := d.client.Object.CompleteMultipartUpload(ctx, dstKey, uploadID, &cos.CompleteMultipartUploadOptions{
		Parts: completed,
	})
	closeResponse(compResp)
	if err != nil {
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
