package otel_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	iofs "io/fs"
	"strings"
	"testing"

	"github.com/goairix/fs/observability/otel/v2"
	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/driver/local"
	"github.com/goairix/fs/v2/fstest"
	"github.com/goairix/fs/v2/memfs"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type capturePutFS struct {
	fs.FS
	gotReader io.Reader
}

func (c *capturePutFS) Put(ctx context.Context, p string, r io.Reader, opts ...fs.PutOption) error {
	c.gotReader = r
	return c.FS.Put(ctx, p, r, opts...)
}

func setupOTelTest(t *testing.T) (*tracetest.InMemoryExporter, *sdkmetric.ManualReader, *sdktrace.TracerProvider, *sdkmetric.MeterProvider) {
	t.Helper()
	spanExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spanExp))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		_ = mp.Shutdown(context.Background())
	})
	return spanExp, reader, tp, mp
}

func collectMetrics(t *testing.T, reader *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect metrics: %v", err)
	}
	return rm
}

func sumBytesMetric(rm metricdata.ResourceMetrics, direction string) int64 {
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "fs.client.bytes" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				if v, ok := dp.Attributes.Value(attribute.Key("fs.direction")); ok && v.AsString() == direction {
					total += dp.Value
				}
			}
		}
	}
	return total
}

func assertNoPathInMetrics(t *testing.T, rm metricdata.ResourceMetrics) {
	t.Helper()
	checkAttrs := func(name string, attrs attribute.Set) {
		if attrs.HasValue(attribute.Key("fs.path")) {
			t.Fatalf("metric %q illegally contains high-cardinality attribute fs.path", name)
		}
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					checkAttrs(m.Name, dp.Attributes)
				}
			case metricdata.Histogram[float64]:
				for _, dp := range d.DataPoints {
					checkAttrs(m.Name, dp.Attributes)
				}
			}
		}
	}
}

func TestWrapSpansAndLowCardinalityMetrics(t *testing.T) {
	ctx := context.Background()
	spanExp, reader, tp, mp := setupOTelTest(t)

	base := memfs.New()
	wrapped := otel.Wrap(base,
		otel.WithDriverName("memfs"),
		otel.WithTracerProvider(tp),
		otel.WithMeterProvider(mp),
		otel.WithPathRedactor(func(string) string { return "***" }),
	)
	defer func() { _ = wrapped.Close() }()

	if err := wrapped.Put(ctx, "secret/doc.txt", strings.NewReader("hello otel")); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.Stat(ctx, "secret/doc.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.List(ctx, "secret"); err != nil {
		t.Fatal(err)
	}
	if err := wrapped.Delete(ctx, "secret/doc.txt"); err != nil {
		t.Fatal(err)
	}
	// Stat 不存在对象应记录 error_type=not_found 且 Span 状态为 Error
	if _, err := wrapped.Stat(ctx, "secret/missing.txt"); !errors.Is(err, fs.ErrNotFound) {
		t.Fatalf("Stat missing err = %v, want ErrNotFound", err)
	}
	// Exists 返回 false 为正常 ok
	if exists, err := wrapped.Exists(ctx, "secret/missing.txt"); err != nil || exists {
		t.Fatalf("Exists missing = (%v, %v), want (false, nil)", exists, err)
	}

	spans := spanExp.GetSpans()
	var sawNotFoundErr, sawExistsOK bool
	for _, sp := range spans {
		for _, kv := range sp.Attributes {
			if kv.Key == "fs.path" && kv.Value.AsString() != "***" {
				t.Fatalf("span %s leaked unredacted fs.path=%q", sp.Name, kv.Value.AsString())
			}
		}
		if sp.Name == "fs.stat" && sp.Status.Code == codes.Error {
			for _, kv := range sp.Attributes {
				if kv.Key == "fs.error_type" && kv.Value.AsString() == "not_found" {
					sawNotFoundErr = true
				}
			}
		}
		if sp.Name == "fs.exists" && sp.Status.Code != codes.Error {
			sawExistsOK = true
		}
	}
	if !sawNotFoundErr {
		t.Fatal("expected fs.stat span with codes.Error and fs.error_type=not_found")
	}
	if !sawExistsOK {
		t.Fatal("expected fs.exists span with non-error status")
	}

	rm := collectMetrics(t, reader)
	assertNoPathInMetrics(t, rm)
	if w := sumBytesMetric(rm, "write"); w != int64(len("hello otel")) {
		t.Fatalf("write bytes = %d, want %d", w, len("hello otel"))
	}
}

func TestWrapDoesNotWrapReadSeeker(t *testing.T) {
	ctx := context.Background()
	_, reader, tp, mp := setupOTelTest(t)

	spy := &capturePutFS{FS: memfs.New()}
	wrapped := otel.Wrap(spy,
		otel.WithDriverName("spy"),
		otel.WithTracerProvider(tp),
		otel.WithMeterProvider(mp),
	)
	defer func() { _ = wrapped.Close() }()

	// 1. *bytes.Reader 必须原样透传（不能被包装，保护驱动快路径与 SDK 自动重试）
	payload := []byte("0123456789abcdef")
	br := bytes.NewReader(payload)
	if err := wrapped.Put(ctx, "seekable.bin", br); err != nil {
		t.Fatal(err)
	}
	if spy.gotReader != br {
		t.Fatalf("otel.Wrap wrapped *bytes.Reader; must pass exact same io.ReadSeeker pointer")
	}

	// 2. 非 seekable 流（io.Pipe）仍应准确记录写入字节
	pipeData := []byte("pipe-stream-payload")
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write(pipeData)
		_ = pw.Close()
	}()
	if err := wrapped.Put(ctx, "pipe.bin", pr); err != nil {
		t.Fatal(err)
	}

	// 3. *bytes.Reader 同时指定显式较小的 WithContentLength 时按显式长度记账
	br2 := bytes.NewReader([]byte("0123456789"))
	if err := wrapped.Put(ctx, "explicit-len.bin", br2, fs.WithContentLength(5)); err != nil {
		t.Fatal(err)
	}
	if spy.gotReader != br2 {
		t.Fatal("otel.Wrap wrapped *bytes.Reader when WithContentLength was set")
	}

	rm := collectMetrics(t, reader)
	wantWrite := int64(len(payload) + len(pipeData) + 5)
	if got := sumBytesMetric(rm, "write"); got != wantWrite {
		t.Fatalf("write bytes = %d, want %d", got, wantWrite)
	}
}

func TestWrapGetCloseIdempotent(t *testing.T) {
	ctx := context.Background()
	spanExp, reader, tp, mp := setupOTelTest(t)

	base := memfs.New()
	wrapped := otel.Wrap(base,
		otel.WithDriverName("memfs"),
		otel.WithTracerProvider(tp),
		otel.WithMeterProvider(mp),
	)
	defer func() { _ = wrapped.Close() }()

	if err := wrapped.Put(ctx, "a.txt", strings.NewReader("0123456789")); err != nil {
		t.Fatal(err)
	}
	spanExp.Reset()

	rc, err := wrapped.Get(ctx, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, rerr := io.ReadFull(rc, buf); rerr != nil {
		t.Fatal(rerr)
	}
	if cerr := rc.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	// 第二次 Close 幂等且不重复结束 Span / 重复记账
	if cerr := rc.Close(); cerr != nil {
		t.Fatal(cerr)
	}

	spans := spanExp.GetSpans()
	getSpans := 0
	for _, sp := range spans {
		if sp.Name == "fs.get" {
			getSpans++
		}
	}
	if getSpans != 1 {
		t.Fatalf("fs.get span count = %d, want 1", getSpans)
	}
	rm := collectMetrics(t, reader)
	if got := sumBytesMetric(rm, "read"); got != 4 {
		t.Fatalf("read bytes = %d, want 4", got)
	}
}

func TestWrapCapabilitiesAndClose(t *testing.T) {
	ctx := context.Background()
	_, _, tp, mp := setupOTelTest(t)

	mem := memfs.New()
	wMem := otel.Wrap(mem, otel.WithTracerProvider(tp), otel.WithMeterProvider(mp))
	if _, ok := fs.AsURLSigner(wMem); !ok {
		t.Fatal("otel.Wrap(memfs) must expose URLSigner via fs.AsURLSigner")
	}
	if _, ok := fs.AsMultipartUploader(wMem); !ok {
		t.Fatal("otel.Wrap(memfs) must expose MultipartUploader")
	}
	if _, ok := fs.AsNativeFileFS(wMem); ok {
		t.Fatal("otel.Wrap(memfs) must not expose NativeFileFS")
	}
	if _, ok := fs.AsPostPolicySigner(wMem); !ok {
		t.Fatal("otel.Wrap(memfs) must expose PostPolicySigner")
	}
	if _, ok := fs.AsTagger(wMem); !ok {
		t.Fatal("otel.Wrap(memfs) must expose Tagger")
	}

	// Close 转发给底层 FS
	if err := wMem.Close(); err != nil {
		t.Fatal(err)
	}
	if err := mem.Put(ctx, "after.txt", strings.NewReader("x")); !errors.Is(err, iofs.ErrClosed) {
		t.Fatalf("underlying mem.Put after wMem.Close err = %v, want ErrClosed", err)
	}

	noURL, err := local.New(local.Config{RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	wLocal := otel.Wrap(noURL, otel.WithTracerProvider(tp), otel.WithMeterProvider(mp))
	defer func() { _ = wLocal.Close() }()
	if _, ok := fs.AsURLResolver(wLocal); ok {
		t.Fatal("otel.Wrap(localNoURL) must not expose URLResolver")
	}
	if _, ok := fs.AsURLSigner(wLocal); ok {
		t.Fatal("otel.Wrap(localNoURL) must not expose URLSigner")
	}
	if _, ok := fs.AsNativeFileFS(wLocal); !ok {
		t.Fatal("otel.Wrap(localNoURL) must expose NativeFileFS")
	}
	if _, ok := fs.AsPostPolicySigner(wLocal); ok {
		t.Fatal("otel.Wrap(localNoURL) must not expose PostPolicySigner")
	}
	if _, ok := fs.AsTagger(wLocal); ok {
		t.Fatal("otel.Wrap(localNoURL) must not expose Tagger")
	}
}

func TestWrapConformanceWithSub(t *testing.T) {
	_, _, tp, mp := setupOTelTest(t)
	fstest.Run(
		t,
		func(t *testing.T) fs.FS {
			w := otel.Wrap(memfs.New(),
				otel.WithDriverName("memfs"),
				otel.WithTracerProvider(tp),
				otel.WithMeterProvider(mp),
			)
			t.Cleanup(func() { _ = w.Close() })
			return w
		},
		fstest.WithMinPartSize(1),
		fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
			base := memfs.New()
			t.Cleanup(func() { _ = base.Close() })
			sub, err := fs.Sub(base, subPath)
			if err != nil {
				t.Fatal(err)
			}
			w := otel.Wrap(sub,
				otel.WithDriverName("memfs-sub"),
				otel.WithTracerProvider(tp),
				otel.WithMeterProvider(mp),
			)
			t.Cleanup(func() { _ = w.Close() })
			return w
		}),
	)
}
