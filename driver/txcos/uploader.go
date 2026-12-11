package txcos

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/goairix/fs"
	"github.com/tencentyun/cos-go-sdk-v5"
)

func (driver *cosFs) Uploader() fs.Uploader {
	return driver
}

func (driver *cosFs) Upload(ctx context.Context, path string, reader io.Reader, opts ...fs.Option) error {
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}
	opt := &cos.ObjectPutOptions{
		ObjectPutHeaderOptions: buildObjectPutHeaderOptions(o.ContentType, o.ContentDisposition),
	}
	if o.Metadata != nil {
		opt.XCosMetaXXX = &http.Header{}
		for k, v := range o.Metadata {
			opt.XCosMetaXXX.Set(fmt.Sprintf("x-cos-meta-%s", k), fmt.Sprintf("%v", v))
		}
	}

	// COS SDK 需要已知长度的 Reader；对 *os.File 等原生类型和 io.Seeker 直接流式传输，
	// 仅对无法获取长度的普通 io.Reader 回退到内存缓冲。
	switch r := reader.(type) {
	case *os.File, *bytes.Reader, *bytes.Buffer, *strings.Reader, *io.LimitedReader:
	default:
		if seeker, ok := r.(io.Seeker); ok {
			cur, err := seeker.Seek(0, io.SeekCurrent)
			if err == nil {
				if end, err := seeker.Seek(0, io.SeekEnd); err == nil {
					if _, err = seeker.Seek(cur, io.SeekStart); err == nil {
						if size := end - cur; size > 0 {
							opt.ContentLength = size
						} else {
							reader = bytes.NewReader(nil)
						}
						break
					}
				}
			}
		}
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, reader); err != nil {
			return err
		}
		reader = bytes.NewReader(buf.Bytes())
	}

	_, err := driver.client.Object.Put(ctx, driver.path(path), reader, opt)
	return err
}

func (driver *cosFs) InitMultipartUpload(ctx context.Context, path string, opts ...fs.Option) (string, error) {
	path = driver.path(path)
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}
	headerOpts := buildObjectPutHeaderOptions(o.ContentType, o.ContentDisposition)
	if o.Metadata != nil {
		headerOpts.XCosMetaXXX = &http.Header{}
		for k, v := range o.Metadata {
			headerOpts.XCosMetaXXX.Set(fmt.Sprintf("x-cos-meta-%s", k), fmt.Sprintf("%v", v))
		}
	}
	options := &cos.InitiateMultipartUploadOptions{
		ObjectPutHeaderOptions: headerOpts,
	}
	res, _, err := driver.client.Object.InitiateMultipartUpload(ctx, path, options)
	if err != nil {
		return "", err
	}
	return res.UploadID, nil
}

func (driver *cosFs) UploadPart(ctx context.Context, path string, uploadID string, partNumber int, data io.Reader, opts ...fs.Option) (string, error) {
	path = driver.path(path)
	res, err := driver.client.Object.UploadPart(ctx, path, uploadID, partNumber, data, nil)
	if err != nil {
		return "", err
	}
	return res.Header.Get("ETag"), nil
}

func (driver *cosFs) CompleteMultipartUpload(ctx context.Context, path string, uploadID string, parts []fs.MultipartPart, opts ...fs.Option) error {
	path = driver.path(path)
	opt := &cos.CompleteMultipartUploadOptions{
		Parts: make([]cos.Object, len(parts)),
	}
	for i, part := range parts {
		opt.Parts[i] = cos.Object{
			PartNumber: part.PartNumber,
			ETag:       part.ETag,
		}
	}
	_, _, err := driver.client.Object.CompleteMultipartUpload(ctx, path, uploadID, opt)
	return err
}

func (driver *cosFs) AbortMultipartUpload(ctx context.Context, path string, uploadID string, opts ...fs.Option) error {
	path = driver.path(path)
	_, err := driver.client.Object.AbortMultipartUpload(ctx, path, uploadID)
	return err
}

func (driver *cosFs) ListMultipartUploads(ctx context.Context, opts ...fs.Option) ([]fs.MultipartUploadInfo, error) {
	var options fs.Options
	for _, opt := range opts {
		opt(&options)
	}
	prefix := options.MultipartPrefix
	if prefix != "" {
		prefix = driver.path(prefix)
	}
	opt := &cos.ListMultipartUploadsOptions{Prefix: prefix}
	uploads := make([]fs.MultipartUploadInfo, 0)
	for {
		result, _, err := driver.client.Bucket.ListMultipartUploads(ctx, opt)
		if err != nil {
			return nil, err
		}
		for _, upload := range result.Uploads {
			createTime, _ := time.Parse(time.RFC3339, upload.Initiated)
			uploads = append(uploads, fs.MultipartUploadInfo{
				UploadID:   upload.UploadID,
				Path:       upload.Key,
				CreateTime: createTime,
			})
		}
		if !result.IsTruncated {
			return uploads, nil
		}
		opt.KeyMarker, opt.UploadIDMarker = result.NextKeyMarker, result.NextUploadIDMarker
	}
}

func (driver *cosFs) ListUploadedParts(ctx context.Context, path string, uploadID string, opts ...fs.Option) ([]fs.MultipartPart, error) {
	path = driver.path(path)
	opt := &cos.ObjectListPartsOptions{}
	parts := make([]fs.MultipartPart, 0)
	for {
		v, _, err := driver.client.Object.ListParts(ctx, path, uploadID, opt)
		if err != nil {
			return nil, err
		}
		for _, part := range v.Parts {
			parts = append(parts, fs.MultipartPart{
				PartNumber: part.PartNumber,
				ETag:       part.ETag,
				Size:       part.Size,
			})
		}
		if !v.IsTruncated || v.NextPartNumberMarker == "" || v.NextPartNumberMarker == opt.PartNumberMarker {
			return parts, nil
		}
		opt.PartNumberMarker = v.NextPartNumberMarker
	}
}
