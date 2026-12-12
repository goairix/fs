// Package otel 提供面向 github.com/goairix/fs/v2 的 OpenTelemetry Tracing 与 Metrics 装饰器。
//
// 行为契约：
//   - 通过 fs.XxxProvider 委托协议精确透传底层 FS 已实现的可选能力接口（须使用 fs.As* 探测）；
//   - Put / UploadPart 绝不包装 io.ReadSeeker，保留驱动免缓冲快路径与云 SDK 自动重试；
//   - Metric 属性严格限定为低基数字段（不含 fs.path），fs.path 仅写入 Trace Span 且支持 WithPathRedactor 脱敏；
//   - Close() 会转发关闭底层 FS（持有所有权，与 fs.Sub 不关闭底层相反）。
package otel

import (
	"context"
	"errors"
	"io"
	iofs "io/fs"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goairix/fs/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const instrumentationName = "github.com/goairix/fs/observability/otel/v2"

// Option 配置 OpenTelemetry 包装器行为。
type Option func(*config)

type config struct {
	driverName     string
	tracerProvider trace.TracerProvider
	meterProvider  metric.MeterProvider
	pathRedactor   func(string) string
}

// WithDriverName 设置记录在 Span 与 Metric 中的驱动名称（如 "s3"、"local"、"alioss"），默认 "unknown"。
func WithDriverName(name string) Option {
	return func(c *config) {
		if name != "" {
			c.driverName = name
		}
	}
}

// WithTracerProvider 设置自定义 TracerProvider，默认使用全局 otel.GetTracerProvider()。
func WithTracerProvider(tp trace.TracerProvider) Option {
	return func(c *config) {
		if tp != nil {
			c.tracerProvider = tp
		}
	}
}

// WithMeterProvider 设置自定义 MeterProvider，默认使用全局 otel.GetMeterProvider()。
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(c *config) {
		if mp != nil {
			c.meterProvider = mp
		}
	}
}

// WithPathRedactor 设置 Trace Span 中 fs.path 属性的脱敏函数；返回空字符串时不记录 fs.path。
func WithPathRedactor(fn func(string) string) Option {
	return func(c *config) {
		c.pathRedactor = fn
	}
}

// Wrap 为任意 fs.FS 添加 OpenTelemetry Tracing 与 Metrics 埋点。
// fsys 为 nil 时返回 nil。Close() 会转发给底层 fsys.Close()。
func Wrap(fsys fs.FS, opts ...Option) fs.FS {
	if fsys == nil {
		return nil
	}
	cfg := config{
		driverName:     "unknown",
		tracerProvider: otel.GetTracerProvider(),
		meterProvider:  otel.GetMeterProvider(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	tracer := cfg.tracerProvider.Tracer(instrumentationName)
	meter := cfg.meterProvider.Meter(instrumentationName)
	duration, _ := meter.Float64Histogram(
		"fs.client.operation.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of filesystem client operations in seconds"),
	)
	operations, _ := meter.Int64Counter(
		"fs.client.operations",
		metric.WithDescription("Total number of filesystem client operations"),
	)
	bytesCounter, _ := meter.Int64Counter(
		"fs.client.bytes",
		metric.WithUnit("By"),
		metric.WithDescription("Total bytes transferred by filesystem client operations"),
	)

	return &wrappedFS{
		inner:        fsys,
		driver:       cfg.driverName,
		redactor:     cfg.pathRedactor,
		tracer:       tracer,
		duration:     duration,
		operations:   operations,
		bytesCounter: bytesCounter,
	}
}

type wrappedFS struct {
	inner        fs.FS
	driver       string
	redactor     func(string) string
	tracer       trace.Tracer
	duration     metric.Float64Histogram
	operations   metric.Int64Counter
	bytesCounter metric.Int64Counter
}

var (
	_ fs.FS                        = (*wrappedFS)(nil)
	_ fs.MultipartUploaderProvider = (*wrappedFS)(nil)
	_ fs.URLResolverProvider       = (*wrappedFS)(nil)
	_ fs.URLSignerProvider         = (*wrappedFS)(nil)
	_ fs.MetadataUpdaterProvider   = (*wrappedFS)(nil)
	_ fs.BatchDeleterProvider      = (*wrappedFS)(nil)
	_ fs.NativeFileFSProvider      = (*wrappedFS)(nil)
	_ fs.PostPolicySignerProvider  = (*wrappedFS)(nil)
	_ fs.TaggerProvider            = (*wrappedFS)(nil)
)

func (w *wrappedFS) startSpan(ctx context.Context, op, p string) (context.Context, trace.Span, time.Time) {
	if ctx == nil {
		ctx = context.Background()
	}
	var attrBuf [3]attribute.KeyValue
	attrs := attrBuf[:0]
	attrs = append(attrs,
		attribute.String("fs.driver", w.driver),
		attribute.String("fs.op", op),
	)
	if p != "" {
		pathVal := p
		if w.redactor != nil {
			pathVal = w.redactor(p)
		}
		if pathVal != "" {
			attrs = append(attrs, attribute.String("fs.path", pathVal))
		}
	}
	spanCtx, span := w.tracer.Start(ctx, "fs."+op,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)
	return spanCtx, span, time.Now()
}

func (w *wrappedFS) endSpan(ctx context.Context, span trace.Span, op string, start time.Time, err error, direction string, nbytes int64) {
	elapsed := time.Since(start).Seconds()
	recording := span.IsRecording()
	var metricBuf [4]attribute.KeyValue
	metricAttrs := metricBuf[:0]
	metricAttrs = append(metricAttrs,
		attribute.String("fs.driver", w.driver),
		attribute.String("fs.op", op),
	)
	if err != nil {
		et := errorType(err)
		if recording {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			span.SetAttributes(attribute.String("fs.error_type", et))
		}
		metricAttrs = append(metricAttrs,
			attribute.String("fs.status", "error"),
			attribute.String("fs.error_type", et),
		)
	} else {
		metricAttrs = append(metricAttrs, attribute.String("fs.status", "ok"))
	}
	if nbytes > 0 {
		if recording {
			span.SetAttributes(attribute.Int64("fs.bytes", nbytes))
		}
		if w.bytesCounter != nil && direction != "" {
			w.bytesCounter.Add(ctx, nbytes, metric.WithAttributeSet(attribute.NewSet(
				attribute.String("fs.driver", w.driver),
				attribute.String("fs.op", op),
				attribute.String("fs.direction", direction),
			)))
		}
	}
	if w.duration != nil || w.operations != nil {
		opt := metric.WithAttributeSet(attribute.NewSet(metricAttrs...))
		if w.duration != nil {
			w.duration.Record(ctx, elapsed, opt)
		}
		if w.operations != nil {
			w.operations.Add(ctx, 1, opt)
		}
	}
	span.End()
}

func errorType(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, iofs.ErrClosed):
		return "closed"
	case errors.Is(err, fs.ErrNotFound):
		return "not_found"
	case errors.Is(err, fs.ErrAlreadyExists):
		return "already_exists"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.Is(err, fs.ErrInvalidPath),
		errors.Is(err, fs.ErrInvalidArgument),
		errors.Is(err, fs.ErrInvalidRange),
		errors.Is(err, fs.ErrIsDir),
		errors.Is(err, fs.ErrNotDir),
		errors.Is(err, fs.ErrTooLarge),
		errors.Is(err, fs.ErrUnsupported):
		return "invalid"
	default:
		return "other"
	}
}

func remainingSeekLen(s io.Seeker) (int64, error) {
	cur, err := s.Seek(0, io.SeekCurrent)
	if err != nil {
		return -1, err
	}
	end, err := s.Seek(0, io.SeekEnd)
	if err != nil {
		return -1, err
	}
	if _, err = s.Seek(cur, io.SeekStart); err != nil {
		return -1, err
	}
	if end < cur {
		return 0, nil
	}
	return end - cur, nil
}

type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

type trackedReadCloser struct {
	rc       io.ReadCloser
	w        *wrappedFS
	ctx      context.Context
	span     trace.Span
	start    time.Time
	readN    atomic.Int64
	readErr  atomic.Pointer[error]
	once     sync.Once
	closeErr error
}

func (t *trackedReadCloser) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	if n > 0 {
		t.readN.Add(int64(n))
	}
	if err != nil && !errors.Is(err, io.EOF) {
		e := err
		t.readErr.CompareAndSwap(nil, &e)
	}
	return n, err
}

func (t *trackedReadCloser) Close() error {
	t.once.Do(func() {
		t.closeErr = t.rc.Close()
		finalErr := t.closeErr
		if finalErr == nil {
			if rp := t.readErr.Load(); rp != nil {
				finalErr = *rp
			}
		}
		t.w.endSpan(t.ctx, t.span, "get", t.start, finalErr, "read", t.readN.Load())
	})
	return t.closeErr
}

// --- 核心 FS 方法 ---

func (w *wrappedFS) Put(ctx context.Context, p string, r io.Reader, opts ...fs.PutOption) error {
	spanCtx, span, start := w.startSpan(ctx, "put", p)
	var (
		body      = r
		knownSize = int64(-1)
		cr        *countingReader
	)
	if r == nil {
		knownSize = 0
	} else if rs, ok := r.(io.ReadSeeker); ok {
		// 不包装 io.ReadSeeker，保持驱动类型判断与 SDK 自动重试；优先尊重显式 ContentLength 避免多余 Seek
		if o := fs.ApplyPutOptions(opts...); o.ContentLength >= 0 {
			knownSize = o.ContentLength
		} else if n, serr := remainingSeekLen(rs); serr == nil {
			knownSize = n
		}
	} else {
		cr = &countingReader{r: r}
		body = cr
	}

	err := w.inner.Put(spanCtx, p, body, opts...)
	var written int64
	if cr != nil {
		written = cr.n.Load()
	} else if err == nil && knownSize > 0 {
		written = knownSize
	}
	w.endSpan(spanCtx, span, "put", start, err, "write", written)
	return err
}

func (w *wrappedFS) Get(ctx context.Context, p string, opts ...fs.GetOption) (io.ReadCloser, error) {
	spanCtx, span, start := w.startSpan(ctx, "get", p)
	rc, err := w.inner.Get(spanCtx, p, opts...)
	if err != nil {
		w.endSpan(spanCtx, span, "get", start, err, "", 0)
		return nil, err
	}
	if rc == nil {
		w.endSpan(spanCtx, span, "get", start, nil, "", 0)
		return nil, nil
	}
	return &trackedReadCloser{
		rc:    rc,
		w:     w,
		ctx:   spanCtx,
		span:  span,
		start: start,
	}, nil
}

func (w *wrappedFS) Stat(ctx context.Context, p string) (*fs.ObjectInfo, error) {
	spanCtx, span, start := w.startSpan(ctx, "stat", p)
	info, err := w.inner.Stat(spanCtx, p)
	w.endSpan(spanCtx, span, "stat", start, err, "", 0)
	return info, err
}

func (w *wrappedFS) Exists(ctx context.Context, p string) (bool, error) {
	spanCtx, span, start := w.startSpan(ctx, "exists", p)
	ok, err := w.inner.Exists(spanCtx, p)
	w.endSpan(spanCtx, span, "exists", start, err, "", 0)
	return ok, err
}

func (w *wrappedFS) Delete(ctx context.Context, p string) error {
	spanCtx, span, start := w.startSpan(ctx, "delete", p)
	err := w.inner.Delete(spanCtx, p)
	w.endSpan(spanCtx, span, "delete", start, err, "", 0)
	return err
}

func (w *wrappedFS) Copy(ctx context.Context, src, dst string) error {
	spanCtx, span, start := w.startSpan(ctx, "copy", dst)
	err := w.inner.Copy(spanCtx, src, dst)
	w.endSpan(spanCtx, span, "copy", start, err, "", 0)
	return err
}

func (w *wrappedFS) Move(ctx context.Context, src, dst string) error {
	spanCtx, span, start := w.startSpan(ctx, "move", dst)
	err := w.inner.Move(spanCtx, src, dst)
	w.endSpan(spanCtx, span, "move", start, err, "", 0)
	return err
}

func (w *wrappedFS) List(ctx context.Context, dir string, opts ...fs.ListOption) (*fs.ListResult, error) {
	spanCtx, span, start := w.startSpan(ctx, "list", dir)
	res, err := w.inner.List(spanCtx, dir, opts...)
	w.endSpan(spanCtx, span, "list", start, err, "", 0)
	return res, err
}

func (w *wrappedFS) Mkdir(ctx context.Context, dir string) error {
	spanCtx, span, start := w.startSpan(ctx, "mkdir", dir)
	err := w.inner.Mkdir(spanCtx, dir)
	w.endSpan(spanCtx, span, "mkdir", start, err, "", 0)
	return err
}

func (w *wrappedFS) DeleteDir(ctx context.Context, dir string, opts ...fs.DirOption) error {
	spanCtx, span, start := w.startSpan(ctx, "delete_dir", dir)
	err := w.inner.DeleteDir(spanCtx, dir, opts...)
	w.endSpan(spanCtx, span, "delete_dir", start, err, "", 0)
	return err
}

func (w *wrappedFS) CopyDir(ctx context.Context, src, dst string, opts ...fs.DirOption) error {
	spanCtx, span, start := w.startSpan(ctx, "copy_dir", dst)
	err := w.inner.CopyDir(spanCtx, src, dst, opts...)
	w.endSpan(spanCtx, span, "copy_dir", start, err, "", 0)
	return err
}

func (w *wrappedFS) MoveDir(ctx context.Context, src, dst string, opts ...fs.DirOption) error {
	spanCtx, span, start := w.startSpan(ctx, "move_dir", dst)
	err := w.inner.MoveDir(spanCtx, src, dst, opts...)
	w.endSpan(spanCtx, span, "move_dir", start, err, "", 0)
	return err
}

func (w *wrappedFS) Close() error {
	spanCtx, span, start := w.startSpan(context.Background(), "close", "")
	err := w.inner.Close()
	w.endSpan(spanCtx, span, "close", start, err, "", 0)
	return err
}

// --- 可选能力委托 ---

func (w *wrappedFS) AsMultipartUploader() (fs.MultipartUploader, bool) {
	u, ok := fs.AsMultipartUploader(w.inner)
	if !ok {
		return nil, false
	}
	return &wrappedMultipartUploader{w: w, inner: u}, true
}

func (w *wrappedFS) AsURLResolver() (fs.URLResolver, bool) {
	r, ok := fs.AsURLResolver(w.inner)
	if !ok {
		return nil, false
	}
	return &wrappedURLResolver{w: w, inner: r}, true
}

func (w *wrappedFS) AsURLSigner() (fs.URLSigner, bool) {
	s, ok := fs.AsURLSigner(w.inner)
	if !ok {
		return nil, false
	}
	return &wrappedURLSigner{w: w, inner: s}, true
}

func (w *wrappedFS) AsMetadataUpdater() (fs.MetadataUpdater, bool) {
	m, ok := fs.AsMetadataUpdater(w.inner)
	if !ok {
		return nil, false
	}
	return &wrappedMetadataUpdater{w: w, inner: m}, true
}

func (w *wrappedFS) AsBatchDeleter() (fs.BatchDeleter, bool) {
	b, ok := fs.AsBatchDeleter(w.inner)
	if !ok {
		return nil, false
	}
	return &wrappedBatchDeleter{w: w, inner: b}, true
}

func (w *wrappedFS) AsNativeFileFS() (fs.NativeFileFS, bool) {
	n, ok := fs.AsNativeFileFS(w.inner)
	if !ok {
		return nil, false
	}
	return &wrappedNativeFileFS{w: w, inner: n}, true
}

func (w *wrappedFS) AsPostPolicySigner() (fs.PostPolicySigner, bool) {
	p, ok := fs.AsPostPolicySigner(w.inner)
	if !ok {
		return nil, false
	}
	return &wrappedPostPolicySigner{w: w, inner: p}, true
}

func (w *wrappedFS) AsTagger() (fs.Tagger, bool) {
	t, ok := fs.AsTagger(w.inner)
	if !ok {
		return nil, false
	}
	return &wrappedTagger{w: w, inner: t}, true
}

// --- 可选能力埋点包装器 ---

type wrappedMultipartUploader struct {
	w     *wrappedFS
	inner fs.MultipartUploader
}

func (u *wrappedMultipartUploader) InitMultipart(ctx context.Context, p string, opts ...fs.MultipartInitOption) (string, error) {
	spanCtx, span, start := u.w.startSpan(ctx, "init_multipart", p)
	id, err := u.inner.InitMultipart(spanCtx, p, opts...)
	u.w.endSpan(spanCtx, span, "init_multipart", start, err, "", 0)
	return id, err
}

func (u *wrappedMultipartUploader) UploadPart(ctx context.Context, p, uploadID string, partNumber int, r io.Reader, size int64) (fs.MultipartPart, error) {
	spanCtx, span, start := u.w.startSpan(ctx, "upload_part", p)
	// 不包装 r，直接按 size 参数记账
	part, err := u.inner.UploadPart(spanCtx, p, uploadID, partNumber, r, size)
	var written int64
	if err == nil && size > 0 {
		written = size
	}
	u.w.endSpan(spanCtx, span, "upload_part", start, err, "write", written)
	return part, err
}

func (u *wrappedMultipartUploader) CompleteMultipart(ctx context.Context, p, uploadID string, parts []fs.MultipartPart) error {
	spanCtx, span, start := u.w.startSpan(ctx, "complete_multipart", p)
	err := u.inner.CompleteMultipart(spanCtx, p, uploadID, parts)
	u.w.endSpan(spanCtx, span, "complete_multipart", start, err, "", 0)
	return err
}

func (u *wrappedMultipartUploader) AbortMultipart(ctx context.Context, p, uploadID string) error {
	spanCtx, span, start := u.w.startSpan(ctx, "abort_multipart", p)
	err := u.inner.AbortMultipart(spanCtx, p, uploadID)
	u.w.endSpan(spanCtx, span, "abort_multipart", start, err, "", 0)
	return err
}

func (u *wrappedMultipartUploader) ListMultiparts(ctx context.Context, opts ...fs.MultipartListOption) ([]fs.MultipartUpload, error) {
	spanCtx, span, start := u.w.startSpan(ctx, "list_multiparts", "")
	res, err := u.inner.ListMultiparts(spanCtx, opts...)
	u.w.endSpan(spanCtx, span, "list_multiparts", start, err, "", 0)
	return res, err
}

func (u *wrappedMultipartUploader) ListParts(ctx context.Context, p, uploadID string) ([]fs.MultipartPart, error) {
	spanCtx, span, start := u.w.startSpan(ctx, "list_parts", p)
	res, err := u.inner.ListParts(spanCtx, p, uploadID)
	u.w.endSpan(spanCtx, span, "list_parts", start, err, "", 0)
	return res, err
}

type wrappedURLResolver struct {
	w     *wrappedFS
	inner fs.URLResolver
}

func (r *wrappedURLResolver) URL(ctx context.Context, p string, opts ...fs.URLOption) (string, error) {
	spanCtx, span, start := r.w.startSpan(ctx, "url", p)
	u, err := r.inner.URL(spanCtx, p, opts...)
	r.w.endSpan(spanCtx, span, "url", start, err, "", 0)
	return u, err
}

func (r *wrappedURLResolver) ParsePath(rawURL string) (string, error) {
	return r.inner.ParsePath(rawURL)
}

type wrappedURLSigner struct {
	w     *wrappedFS
	inner fs.URLSigner
}

func (s *wrappedURLSigner) SignGetURL(ctx context.Context, p string, opts ...fs.URLOption) (string, error) {
	spanCtx, span, start := s.w.startSpan(ctx, "sign_get_url", p)
	u, err := s.inner.SignGetURL(spanCtx, p, opts...)
	s.w.endSpan(spanCtx, span, "sign_get_url", start, err, "", 0)
	return u, err
}

func (s *wrappedURLSigner) SignPutURL(ctx context.Context, p string, opts ...fs.URLOption) (string, error) {
	spanCtx, span, start := s.w.startSpan(ctx, "sign_put_url", p)
	u, err := s.inner.SignPutURL(spanCtx, p, opts...)
	s.w.endSpan(spanCtx, span, "sign_put_url", start, err, "", 0)
	return u, err
}

type wrappedMetadataUpdater struct {
	w     *wrappedFS
	inner fs.MetadataUpdater
}

func (m *wrappedMetadataUpdater) GetMetadata(ctx context.Context, p string) (fs.Metadata, error) {
	spanCtx, span, start := m.w.startSpan(ctx, "get_metadata", p)
	meta, err := m.inner.GetMetadata(spanCtx, p)
	m.w.endSpan(spanCtx, span, "get_metadata", start, err, "", 0)
	return meta, err
}

func (m *wrappedMetadataUpdater) SetMetadata(ctx context.Context, p string, metadata fs.Metadata, opts ...fs.MetadataOption) error {
	spanCtx, span, start := m.w.startSpan(ctx, "set_metadata", p)
	err := m.inner.SetMetadata(spanCtx, p, metadata, opts...)
	m.w.endSpan(spanCtx, span, "set_metadata", start, err, "", 0)
	return err
}

type wrappedBatchDeleter struct {
	w     *wrappedFS
	inner fs.BatchDeleter
}

func (b *wrappedBatchDeleter) DeleteBatch(ctx context.Context, paths []string) error {
	spanCtx, span, start := b.w.startSpan(ctx, "delete_batch", "")
	err := b.inner.DeleteBatch(spanCtx, paths)
	b.w.endSpan(spanCtx, span, "delete_batch", start, err, "", 0)
	return err
}

type wrappedNativeFileFS struct {
	w     *wrappedFS
	inner fs.NativeFileFS
}

func (n *wrappedNativeFileFS) OpenFile(ctx context.Context, p string, flag int, perm iofs.FileMode) (fs.File, error) {
	spanCtx, span, start := n.w.startSpan(ctx, "open_file", p)
	f, err := n.inner.OpenFile(spanCtx, p, flag, perm)
	n.w.endSpan(spanCtx, span, "open_file", start, err, "", 0)
	return f, err
}

type wrappedPostPolicySigner struct {
	w     *wrappedFS
	inner fs.PostPolicySigner
}

func (p *wrappedPostPolicySigner) SignPostPolicy(ctx context.Context, objPath string, opts ...fs.PostPolicyOption) (*fs.PostPolicy, error) {
	spanCtx, span, start := p.w.startSpan(ctx, "sign_post_policy", objPath)
	policy, err := p.inner.SignPostPolicy(spanCtx, objPath, opts...)
	p.w.endSpan(spanCtx, span, "sign_post_policy", start, err, "", 0)
	return policy, err
}

type wrappedTagger struct {
	w     *wrappedFS
	inner fs.Tagger
}

func (t *wrappedTagger) GetTags(ctx context.Context, p string) (fs.Tags, error) {
	spanCtx, span, start := t.w.startSpan(ctx, "get_tags", p)
	tags, err := t.inner.GetTags(spanCtx, p)
	t.w.endSpan(spanCtx, span, "get_tags", start, err, "", 0)
	return tags, err
}

func (t *wrappedTagger) SetTags(ctx context.Context, p string, tags fs.Tags) error {
	spanCtx, span, start := t.w.startSpan(ctx, "set_tags", p)
	err := t.inner.SetTags(spanCtx, p, tags)
	t.w.endSpan(spanCtx, span, "set_tags", start, err, "", 0)
	return err
}

func (t *wrappedTagger) DeleteTags(ctx context.Context, p string) error {
	spanCtx, span, start := t.w.startSpan(ctx, "delete_tags", p)
	err := t.inner.DeleteTags(spanCtx, p)
	t.w.endSpan(spanCtx, span, "delete_tags", start, err, "", 0)
	return err
}
