package txcos

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/goairix/fs"
	"github.com/tencentyun/cos-go-sdk-v5"
)

type cosWriter struct {
	ctx                context.Context
	client             *cos.Client
	path               string
	buffer             *bytes.Buffer
	written            bool
	metadata           fs.Metadata
	contentType        string
	contentDisposition string
}

func newCosWriter(ctx context.Context, client *cos.Client, path string, opts ...fs.Option) *cosWriter {
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}

	writer := &cosWriter{
		ctx:    ctx,
		client: client,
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

func (w *cosWriter) Write(p []byte) (n int, err error) {
	select {
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	default:
		w.written = true
		return w.buffer.Write(p)
	}
}

func buildObjectPutHeaderOptions(contentType, contentDisposition string) *cos.ObjectPutHeaderOptions {
	return &cos.ObjectPutHeaderOptions{
		ContentType:        contentType,
		ContentDisposition: contentDisposition,
	}
}

func (w *cosWriter) Close() error {
	opt := &cos.ObjectPutOptions{
		ObjectPutHeaderOptions: buildObjectPutHeaderOptions(w.contentType, w.contentDisposition),
	}
	if w.metadata != nil {
		opt.XCosMetaXXX = &http.Header{}
		for k, v := range w.metadata {
			opt.XCosMetaXXX.Set(fmt.Sprintf("x-cos-meta-%s", k), fmt.Sprintf("%v", v))
		}
	}

	_, err := w.client.Object.Put(w.ctx, w.path, bytes.NewReader(w.buffer.Bytes()), opt)
	return err
}

type cosReadWriter struct {
	*cosWriter
	reader    io.ReadCloser
	writeOnly bool
}

func newCosReadWriter(ctx context.Context, client *cos.Client, path string, writeOnly bool, opts ...fs.Option) *cosReadWriter {
	return &cosReadWriter{
		cosWriter: newCosWriter(ctx, client, path, opts...),
		writeOnly: writeOnly,
	}
}

func (rw *cosReadWriter) Read(p []byte) (n int, err error) {
	if rw.writeOnly {
		return 0, fmt.Errorf("cannot read from write-only file")
	}
	if rw.reader == nil {
		output, err := rw.client.Object.Get(rw.ctx, rw.path, nil)
		if err != nil {
			return 0, err
		}
		rw.reader = output.Body
	}
	return rw.reader.Read(p)
}

func (rw *cosReadWriter) Close() error {
	var readCloseErr error
	if rw.reader != nil {
		readCloseErr = rw.reader.Close()
	}
	if rw.writeOnly || rw.written {
		if err := rw.cosWriter.Close(); err != nil {
			return err
		}
	}
	return readCloseErr
}

type cosReadOnlyWrapper struct {
	reader io.ReadCloser
}

func newCosReadOnlyWrapper(reader io.ReadCloser) *cosReadOnlyWrapper {
	return &cosReadOnlyWrapper{reader: reader}
}

func (w *cosReadOnlyWrapper) Read(p []byte) (n int, err error) {
	return w.reader.Read(p)
}

func (w *cosReadOnlyWrapper) Write(_ []byte) (n int, err error) {
	return 0, fmt.Errorf("cannot write to read-only file")
}

func (w *cosReadOnlyWrapper) Close() error {
	return w.reader.Close()
}
