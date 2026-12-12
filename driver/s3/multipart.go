package s3

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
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

	input := &s3.CreateMultipartUploadInput{
		Bucket:      aws.String(d.config.BucketName),
		Key:         aws.String(key),
		ContentType: aws.String(fs.InferContentType(logical, o.ContentType)),
	}
	if o.ContentDisposition != "" {
		input.ContentDisposition = aws.String(o.ContentDisposition)
	}
	if o.CacheControl != "" {
		input.CacheControl = aws.String(o.CacheControl)
	}
	if len(meta) > 0 {
		input.Metadata = meta
	}
	if o.StorageClass != "" {
		input.StorageClass = toS3StorageClass(o.StorageClass)
	}

	out, err := d.client.CreateMultipartUpload(ctx, input)
	if err != nil {
		return "", mapError("init_multipart", p, err)
	}
	if out == nil {
		return "", fs.WrapPathError("init_multipart", p, fmt.Errorf("s3: empty create multipart response"))
	}
	return aws.ToString(out.UploadId), nil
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
	var apiOpts []func(*s3.Options)
	if size == 0 || body == nil {
		body = bytes.NewReader(nil)
	} else if _, ok := body.(io.ReadSeeker); !ok {
		// 非 seekable 流但调用方已提供精确 size：用 UNSIGNED-PAYLOAD 配合精确 Content-Length 直传
		apiOpts = append(apiOpts,
			func(so *s3.Options) {
				so.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			},
			s3.WithAPIOptions(v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware),
		)
	}

	out, err := d.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        aws.String(d.config.BucketName),
		Key:           aws.String(key),
		UploadId:      aws.String(uploadID),
		PartNumber:    aws.Int32(int32(partNumber)),
		Body:          body,
		ContentLength: aws.Int64(size),
	}, apiOpts...)
	if err != nil {
		return fs.MultipartPart{}, mapError("upload_part", p, err)
	}
	var etag string
	if out != nil {
		etag = strings.Trim(aws.ToString(out.ETag), `"`)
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
	completed := make([]types.CompletedPart, len(parts))
	for i, part := range parts {
		completed[i] = types.CompletedPart{
			PartNumber: aws.Int32(int32(part.PartNumber)),
			ETag:       aws.String(quoteETag(part.ETag)),
		}
	}
	_, err = d.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(d.config.BucketName),
		Key:             aws.String(key),
		UploadId:        aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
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
	_, err = d.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(d.config.BucketName),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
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

	listWithPrefix := func(queryPrefix string) ([]fs.MultipartUpload, error) {
		input := &s3.ListMultipartUploadsInput{
			Bucket: aws.String(d.config.BucketName),
		}
		if queryPrefix != "" {
			input.Prefix = aws.String(queryPrefix)
		}

		items := make([]fs.MultipartUpload, 0)
		for {
			out, err := d.client.ListMultipartUploads(ctx, input)
			if err != nil {
				return nil, mapError("list_multiparts", o.Prefix, err)
			}
			if out == nil {
				break
			}
			for _, u := range out.Uploads {
				k := aws.ToString(u.Key)
				if backendPrefix != "" && !strings.HasPrefix(k, backendPrefix) {
					continue
				}
				logical, ok := d.scope.FromBackend(k)
				if !ok {
					continue
				}
				items = append(items, fs.MultipartUpload{
					UploadID:   aws.ToString(u.UploadId),
					Path:       logical,
					CreateTime: aws.ToTime(u.Initiated),
				})
			}
			if !aws.ToBool(out.IsTruncated) {
				break
			}
			input.KeyMarker = out.NextKeyMarker
			input.UploadIdMarker = out.NextUploadIdMarker
		}
		return items, nil
	}

	uploads, err := listWithPrefix(backendPrefix)
	if err != nil {
		return nil, err
	}
	// 自定义 Endpoint（如 MinIO）上对目录前缀 ListMultipartUploads 可能返回空，回退无前缀查询并在客户端过滤。
	if len(uploads) == 0 && backendPrefix != "" && d.config.Endpoint != "" {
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

	paginator := s3.NewListPartsPaginator(d.client, &s3.ListPartsInput{
		Bucket:   aws.String(d.config.BucketName),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	})
	parts := make([]fs.MultipartPart, 0)
	for paginator.HasMorePages() {
		out, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, mapError("list_parts", p, err)
		}
		if out == nil {
			continue
		}
		for _, part := range out.Parts {
			parts = append(parts, fs.MultipartPart{
				PartNumber: int(aws.ToInt32(part.PartNumber)),
				ETag:       strings.Trim(aws.ToString(part.ETag), `"`),
				Size:       aws.ToInt64(part.Size),
			})
		}
	}
	return parts, nil
}

// copyMultipart 使用 UploadPartCopy 处理超过单次 CopyObject 上限（5 GiB）的对象拷贝或元数据替换。
func (d *Driver) copyMultipart(ctx context.Context, op, logicalPath, srcKey, dstKey string, totalSize int64, ct, cd, cc string, meta fs.Metadata) error {
	partSize := fs.ComputePartSize(defaultCopyPartSize, totalSize)
	initInput := &s3.CreateMultipartUploadInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(dstKey),
	}
	if ct != "" {
		initInput.ContentType = aws.String(ct)
	}
	if cd != "" {
		initInput.ContentDisposition = aws.String(cd)
	}
	if cc != "" {
		initInput.CacheControl = aws.String(cc)
	}
	if len(meta) > 0 {
		initInput.Metadata = meta
	}

	initOut, err := d.client.CreateMultipartUpload(ctx, initInput)
	if err != nil {
		return mapError(op, logicalPath, err)
	}
	if initOut == nil {
		return fs.WrapPathError(op, logicalPath, fmt.Errorf("s3: empty create multipart response"))
	}
	uploadID := aws.ToString(initOut.UploadId)
	abort := func() {
		_, _ = d.client.AbortMultipartUpload(context.WithoutCancel(ctx), &s3.AbortMultipartUploadInput{
			Bucket:   aws.String(d.config.BucketName),
			Key:      aws.String(dstKey),
			UploadId: aws.String(uploadID),
		})
	}

	copySource := d.copySource(srcKey)
	var completed []types.CompletedPart
	partNum := int32(1)
	for offset := int64(0); offset < totalSize; offset += partSize {
		end := offset + partSize - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		res, cerr := d.client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
			Bucket:          aws.String(d.config.BucketName),
			Key:             aws.String(dstKey),
			UploadId:        aws.String(uploadID),
			PartNumber:      aws.Int32(partNum),
			CopySource:      aws.String(copySource),
			CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", offset, end)),
		})
		if cerr != nil {
			abort()
			return mapError(op, logicalPath, cerr)
		}
		var etag string
		if res != nil && res.CopyPartResult != nil {
			etag = aws.ToString(res.CopyPartResult.ETag)
		}
		completed = append(completed, types.CompletedPart{
			PartNumber: aws.Int32(partNum),
			ETag:       aws.String(etag),
		})
		partNum++
	}

	if _, err = d.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(d.config.BucketName),
		Key:             aws.String(dstKey),
		UploadId:        aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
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
