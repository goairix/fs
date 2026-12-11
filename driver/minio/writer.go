package minio

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/goairix/fs"
	"github.com/minio/minio-go/v7"
)

// minioWriter 实现 io.WriteCloser 接口
type minioWriter struct {
	ctx                context.Context
	client             *minio.Client
	bucket             string
	path               string
	buffer             *bytes.Buffer
	written            bool
	metadata           fs.Metadata
	contentType        string
	contentDisposition string
}

func newMinioWriter(ctx context.Context, client *minio.Client, bucket, path string, opts ...fs.Option) *minioWriter {
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}

	writer := &minioWriter{
		ctx:    ctx,
		client: client,
		bucket: bucket,
		path:   path,
		buffer: bytes.NewBuffer(nil),
	}

	if o.ContentType != "" {
		writer.contentType = o.ContentType
	}
	if o.ContentDisposition != "" {
		writer.contentDisposition = o.ContentDisposition
	}
	if o.Metadata != nil {
		writer.metadata = o.Metadata
	}

	return writer
}

func (w *minioWriter) Write(p []byte) (n int, err error) {
	select {
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	default:
		w.written = true
		return w.buffer.Write(p)
	}
}

func buildPutObjectOptions(contentType, contentDisposition string, metadata fs.Metadata) minio.PutObjectOptions {
	options := minio.PutObjectOptions{
		ContentType:        contentType,
		ContentDisposition: contentDisposition,
	}
	if metadata != nil {
		options.UserMetadata = make(map[string]string, len(metadata))
		for key, value := range metadata {
			options.UserMetadata[key] = fmt.Sprintf("%v", value)
		}
	}
	return options
}

func (w *minioWriter) Close() error {
	select {
	case <-w.ctx.Done():
		return w.ctx.Err()
	default:
		opts := buildPutObjectOptions(w.contentType, w.contentDisposition, w.metadata)

		_, err := w.client.PutObject(
			w.ctx,
			w.bucket,
			w.path,
			bytes.NewReader(w.buffer.Bytes()),
			int64(w.buffer.Len()),
			opts,
		)
		return err
	}
}

// minioReadWriter 实现 io.ReadWriteCloser 接口
type minioReadWriter struct {
	*minioWriter
	reader    io.ReadCloser
	writeOnly bool
}

func newMinioReadWriter(ctx context.Context, client *minio.Client, bucket, path string, writeOnly bool, opts ...fs.Option) *minioReadWriter {
	return &minioReadWriter{
		minioWriter: newMinioWriter(ctx, client, bucket, path, opts...),
		writeOnly:   writeOnly,
	}
}

func (rw *minioReadWriter) Read(p []byte) (n int, err error) {
	if rw.writeOnly {
		return 0, fmt.Errorf("cannot read from write-only file")
	}
	if rw.reader == nil {
		var err error
		rw.reader, err = rw.client.GetObject(
			rw.ctx,
			rw.bucket,
			rw.path,
			minio.GetObjectOptions{},
		)
		if err != nil {
			return 0, err
		}
	}
	return rw.reader.Read(p)
}

func (rw *minioReadWriter) Close() error {
	var readCloseErr error
	if rw.reader != nil {
		readCloseErr = rw.reader.Close()
	}
	if rw.writeOnly || rw.written {
		if err := rw.minioWriter.Close(); err != nil {
			return err
		}
	}
	return readCloseErr
}

// minioReadOnlyWrapper 包装只读流为 ReadWriteCloser
type minioReadOnlyWrapper struct {
	reader io.ReadCloser
}

func newMinioReadOnlyWrapper(reader io.ReadCloser) *minioReadOnlyWrapper {
	return &minioReadOnlyWrapper{reader: reader}
}

func (w *minioReadOnlyWrapper) Read(p []byte) (n int, err error) {
	return w.reader.Read(p)
}

func (w *minioReadOnlyWrapper) Write(_ []byte) (n int, err error) {
	return 0, fmt.Errorf("cannot write to read-only file")
}

func (w *minioReadOnlyWrapper) Close() error {
	return w.reader.Close()
}
