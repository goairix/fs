package hwobs

import (
	"context"
	"fmt"
	"io"

	"github.com/goairix/fs"
	"github.com/goairix/fs/internal/sizedreader"
	"github.com/huaweicloud/huaweicloud-sdk-go-obs/obs"
)

func (driver *obsFs) Uploader() fs.Uploader {
	return driver
}

func (driver *obsFs) Upload(ctx context.Context, path string, reader io.Reader, opts ...fs.Option) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}
	body, size, err := sizedreader.Resolve(reader)
	if err != nil {
		return err
	}
	input := buildPutObjectInput(
		driver.config.BucketName,
		driver.path(path),
		body,
		o.ContentType,
		o.ContentDisposition,
		o.Metadata,
	)
	input.ContentLength = size
	_, err = driver.client.PutObject(input)
	return err
}

func buildInitiateMultipartUploadInput(bucket, path string, options *fs.Options) *obs.InitiateMultipartUploadInput {
	input := &obs.InitiateMultipartUploadInput{}
	input.Bucket = bucket
	input.Key = path
	input.ContentType = options.ContentType
	input.ContentDisposition = options.ContentDisposition
	if options.Metadata != nil {
		input.Metadata = make(map[string]string, len(options.Metadata))
		for key, value := range options.Metadata {
			input.Metadata[key] = fmt.Sprintf("%v", value)
		}
	}
	return input
}

func (driver *obsFs) InitMultipartUpload(ctx context.Context, path string, opts ...fs.Option) (string, error) {
	path = driver.path(path)
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}
	input := buildInitiateMultipartUploadInput(driver.config.BucketName, path, o)

	output, err := driver.client.InitiateMultipartUpload(input)
	if err != nil {
		return "", err
	}

	return output.UploadId, nil
}

func (driver *obsFs) UploadPart(ctx context.Context, path string, uploadID string, partNumber int, data io.Reader, opts ...fs.Option) (string, error) {
	path = driver.path(path)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	body, size, err := sizedreader.Resolve(data)
	if err != nil {
		return "", err
	}
	input := &obs.UploadPartInput{
		Bucket:     driver.config.BucketName,
		Key:        path,
		PartNumber: partNumber,
		UploadId:   uploadID,
		Body:       body,
		PartSize:   size,
	}
	output, err := driver.client.UploadPart(input)
	if err != nil {
		return "", err
	}
	return output.ETag, nil
}

func (driver *obsFs) CompleteMultipartUpload(ctx context.Context, path string, uploadID string, parts []fs.MultipartPart, opts ...fs.Option) error {
	path = driver.path(path)
	obsParts := make([]obs.Part, len(parts))
	for i, part := range parts {
		obsParts[i] = obs.Part{
			PartNumber: part.PartNumber,
			ETag:       part.ETag,
		}
	}
	input := &obs.CompleteMultipartUploadInput{
		Bucket:   driver.config.BucketName,
		Key:      path,
		UploadId: uploadID,
		Parts:    obsParts,
	}
	_, err := driver.client.CompleteMultipartUpload(input)
	return err
}

func (driver *obsFs) AbortMultipartUpload(ctx context.Context, path string, uploadID string, opts ...fs.Option) error {
	path = driver.path(path)
	input := &obs.AbortMultipartUploadInput{
		Bucket:   driver.config.BucketName,
		Key:      path,
		UploadId: uploadID,
	}

	_, err := driver.client.AbortMultipartUpload(input)
	return err
}

func (driver *obsFs) ListMultipartUploads(ctx context.Context, opts ...fs.Option) ([]fs.MultipartUploadInfo, error) {
	var options fs.Options
	for _, opt := range opts {
		opt(&options)
	}
	prefix := options.MultipartPrefix
	if prefix != "" {
		prefix = driver.path(prefix)
	}
	input := &obs.ListMultipartUploadsInput{
		Bucket: driver.config.BucketName,
		Prefix: prefix,
	}
	uploads := make([]fs.MultipartUploadInfo, 0)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		output, err := driver.client.ListMultipartUploads(input)
		if err != nil {
			return nil, err
		}
		for _, upload := range output.Uploads {
			uploads = append(uploads, fs.MultipartUploadInfo{
				UploadID:   upload.UploadId,
				Path:       upload.Key,
				CreateTime: upload.Initiated,
			})
		}
		if !output.IsTruncated {
			return uploads, nil
		}
		input.KeyMarker, input.UploadIdMarker = output.NextKeyMarker, output.NextUploadIdMarker
	}
}

func (driver *obsFs) ListUploadedParts(ctx context.Context, path string, uploadID string, opts ...fs.Option) ([]fs.MultipartPart, error) {
	path = driver.path(path)
	input := &obs.ListPartsInput{
		Bucket:   driver.config.BucketName,
		Key:      path,
		UploadId: uploadID,
	}

	parts := make([]fs.MultipartPart, 0)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		output, err := driver.client.ListParts(input)
		if err != nil {
			return nil, err
		}
		for _, part := range output.Parts {
			parts = append(parts, fs.MultipartPart{
				PartNumber: part.PartNumber,
				ETag:       part.ETag,
				Size:       part.Size,
			})
		}
		if !output.IsTruncated {
			return parts, nil
		}
		if output.NextPartNumberMarker <= input.PartNumberMarker {
			return parts, nil
		}
		input.PartNumberMarker = output.NextPartNumberMarker
	}
}
