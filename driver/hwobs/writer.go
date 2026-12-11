package hwobs

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/goairix/fs"
	"github.com/huaweicloud/huaweicloud-sdk-go-obs/obs"
)

// obsWriter 实现 io.WriteCloser 接口
type obsWriter struct {
	ctx                context.Context
	client             *obs.ObsClient
	bucket             string
	path               string
	buffer             *bytes.Buffer
	written            bool
	metadata           fs.Metadata
	contentType        string
	contentDisposition string
}

func newObsWriter(ctx context.Context, client *obs.ObsClient, bucket, path string, opts ...fs.Option) *obsWriter {
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}

	writer := &obsWriter{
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

func (w *obsWriter) Write(p []byte) (n int, err error) {
	select {
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	default:
		w.written = true
		return w.buffer.Write(p)
	}
}

func buildPutObjectInput(bucket, path string, body io.Reader, contentType, contentDisposition string, metadata fs.Metadata) *obs.PutObjectInput {
	input := &obs.PutObjectInput{Body: body}
	input.Bucket = bucket
	input.Key = path
	input.ContentType = contentType
	input.ContentDisposition = contentDisposition
	if metadata != nil {
		input.Metadata = make(map[string]string, len(metadata))
		for key, value := range metadata {
			input.Metadata[key] = fmt.Sprintf("%v", value)
		}
	}
	return input
}

func (w *obsWriter) Close() error {
	select {
	case <-w.ctx.Done():
		return w.ctx.Err()
	default:
		input := buildPutObjectInput(
			w.bucket,
			w.path,
			bytes.NewReader(w.buffer.Bytes()),
			w.contentType,
			w.contentDisposition,
			w.metadata,
		)

		_, err := w.client.PutObject(input)
		return err
	}
}

// obsReadWriter 实现 io.ReadWriteCloser 接口
type obsReadWriter struct {
	*obsWriter
	reader    io.ReadCloser
	writeOnly bool
}

func newObsReadWriter(ctx context.Context, client *obs.ObsClient, bucket, path string, writeOnly bool, opts ...fs.Option) *obsReadWriter {
	return &obsReadWriter{
		obsWriter: newObsWriter(ctx, client, bucket, path, opts...),
		writeOnly: writeOnly,
	}
}

func (rw *obsReadWriter) Read(p []byte) (n int, err error) {
	if rw.writeOnly {
		return 0, fmt.Errorf("cannot read from write-only file")
	}
	if rw.reader == nil {
		input := &obs.GetObjectInput{}
		input.Bucket = rw.bucket
		input.Key = rw.path
		output, err := rw.client.GetObject(input)
		if err != nil {
			return 0, err
		}
		rw.reader = output.Body
	}
	return rw.reader.Read(p)
}

func (rw *obsReadWriter) Close() error {
	var readCloseErr error
	if rw.reader != nil {
		readCloseErr = rw.reader.Close()
	}
	if rw.writeOnly || rw.written {
		if err := rw.obsWriter.Close(); err != nil {
			return err
		}
	}
	return readCloseErr
}

// obsReadOnlyWrapper 包装只读流为 ReadWriteCloser
type obsReadOnlyWrapper struct {
	reader io.ReadCloser
}

func newObsReadOnlyWrapper(reader io.ReadCloser) *obsReadOnlyWrapper {
	return &obsReadOnlyWrapper{reader: reader}
}

func (w *obsReadOnlyWrapper) Read(p []byte) (n int, err error) {
	return w.reader.Read(p)
}

func (w *obsReadOnlyWrapper) Write(_ []byte) (n int, err error) {
	return 0, fmt.Errorf("cannot write to read-only file")
}

func (w *obsReadOnlyWrapper) Close() error {
	return w.reader.Close()
}
