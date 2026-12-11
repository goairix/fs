package minio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goairix/fs/v2"
)

type nonSeekReader struct{ r io.Reader }

func (n nonSeekReader) Read(p []byte) (int, error) { return n.r.Read(p) }

func TestMinIOPutNonSeekableContentLengthAndPartSize(t *testing.T) {
	var (
		mu       sync.Mutex
		putCount int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		switch {
		case q.Has("location"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<LocationConstraint>us-east-1</LocationConstraint>`)
		case req.Method == http.MethodPost && q.Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>test-bucket</Bucket><Key>big.bin</Key><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`)
		case req.Method == http.MethodPut:
			body, _ := io.ReadAll(req.Body)
			if len(req.TransferEncoding) > 0 || req.ContentLength != int64(len(body)) {
				t.Errorf("PUT %s: ContentLength=%d TransferEncoding=%v body=%d", req.URL, req.ContentLength, req.TransferEncoding, len(body))
			}
			mu.Lock()
			putCount++
			mu.Unlock()
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusOK)
		case req.Method == http.MethodPost && q.Get("uploadId") == "up-1":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>test-bucket</Bucket><Key>big.bin</Key><ETag>"done"</ETag></CompleteMultipartUploadResult>`)
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	drv, err := New(Config{
		Endpoint:        srv.URL,
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "test-bucket",
		Location:        "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = drv.Put(context.Background(), "big.bin", nonSeekReader{r: bytes.NewReader(bytes.Repeat([]byte("a"), 1024))}); err != nil {
		t.Fatalf("Put non-seekable: %v", err)
	}
	if putCount != 1 {
		t.Fatalf("putCount = %d, want 1", putCount)
	}
	if unknownSizePartSize != 16<<20 {
		t.Fatalf("unknownSizePartSize = %d, want 16 MiB", unknownSizePartSize)
	}
}

func TestMinIOListLimitCancelsGoroutineAndHidesOutOfScope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<LocationConstraint>us-east-1</LocationConstraint>`)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<ListBucketResult>
			<Name>test-bucket</Name>
			<IsTruncated>false</IsTruncated>
			<Contents><Key>tenant/</Key><Size>0</Size><LastModified>2026-11-21T00:00:00.000Z</LastModified></Contents>
			<Contents><Key>other/leak.txt</Key><Size>1</Size><LastModified>2026-11-21T00:00:00.000Z</LastModified></Contents>
			<Contents><Key>tenant/a.txt</Key><Size>1</Size><LastModified>2026-11-21T00:00:00.000Z</LastModified></Contents>
			<Contents><Key>tenant/b.txt</Key><Size>2</Size><LastModified>2026-11-21T00:00:00.000Z</LastModified></Contents>
			<Contents><Key>tenant/c.txt</Key><Size>3</Size><LastModified>2026-11-21T00:00:00.000Z</LastModified></Contents>
		</ListBucketResult>`)
	}))
	defer srv.Close()

	drv, err := New(Config{
		Endpoint:        srv.URL,
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "test-bucket",
		SubPath:         "/tenant/",
		Location:        "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Warm up HTTP transport keep-alive pool, then verify repeated Limit-truncated
	// List calls do not accumulate ListObjects goroutines.
	res, err := drv.List(context.Background(), "", fs.WithLimit(2))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 2 || !res.HasMore || res.Items[0].Path != "a.txt" || res.Items[1].Path != "b.txt" {
		t.Fatalf("unexpected ListResult: %+v", res)
	}

	before := runtime.NumGoroutine()
	for range 20 {
		if _, err = drv.List(context.Background(), "", fs.WithLimit(2)); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("possible ListObjects goroutine leak across 20 calls: before=%d after=%d", before, after)
	}
}

func TestMinIOSetMetadataPreservesContentTypeAndPrivateNonSSLURL(t *testing.T) {
	var copyDirective, copyCT, copyMeta string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<LocationConstraint>us-east-1</LocationConstraint>`)
			return
		}
		switch req.Method {
		case http.MethodHead:
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Length", "10")
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2026 15:04:05 GMT")
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			copyDirective = req.Header.Get("X-Amz-Metadata-Directive")
			copyCT = req.Header.Get("Content-Type")
			copyMeta = req.Header.Get("X-Amz-Meta-Author")
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"e2"</ETag><LastModified>2026-11-21T00:00:00.000Z</LastModified></CopyObjectResult>`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	drv, err := New(Config{
		Endpoint:        srv.URL,
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		UseSSL:          false,
		BucketName:      "assets",
		SubPath:         "tenant",
		Location:        "us-east-1",
		AccessMode:      fs.Private,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = drv.SetMetadata(ctx, "doc.pdf", fs.Metadata{"Author": "alice"}); err != nil {
		t.Fatal(err)
	}
	if copyDirective != "REPLACE" || copyCT != "application/pdf" || copyMeta != "alice" {
		t.Fatalf("directive=%q ct=%q meta=%q", copyDirective, copyCT, copyMeta)
	}

	// Private + UseSSL=false URL must be non-empty http:// URL and round-trip via ParsePath.
	u, err := drv.URL(ctx, "doc.pdf")
	if err != nil || u == "" || !strings.HasPrefix(u, "http://") {
		t.Fatalf("private non-SSL URL = (%q, %v)", u, err)
	}
	parsed, err := drv.ParsePath(u)
	if err != nil || parsed != "doc.pdf" {
		t.Fatalf("ParsePath(%q) = (%q, %v)", u, parsed, err)
	}
}

func TestMinIOErrorMapping(t *testing.T) {
	cases := []struct {
		code   string
		status int
		want   error
	}{
		{"NoSuchKey", 404, fs.ErrNotFound},
		{"AccessDenied", 403, fs.ErrPermission},
		{"InvalidRange", 416, fs.ErrInvalidRange},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Query().Has("location") {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, `<LocationConstraint>us-east-1</LocationConstraint>`)
					return
				}
				if req.Method == http.MethodGet && req.URL.Query().Has("list-type") {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, `<ListBucketResult><Name>test-bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`)
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(tc.status)
				if req.Method != http.MethodHead {
					_, _ = fmt.Fprintf(w, `<Error><Code>%s</Code><Message>err</Message></Error>`, tc.code)
				}
			}))
			defer srv.Close()

			drv, err := New(Config{
				Endpoint:        srv.URL,
				AccessKeyID:     "ak",
				SecretAccessKey: "sk",
				BucketName:      "test-bucket",
				Location:        "us-east-1",
			})
			if err != nil {
				t.Fatal(err)
			}
			var got error
			if tc.code == "InvalidRange" {
				_, got = drv.Get(context.Background(), "x.txt", fs.WithRange(100, 10))
			} else {
				_, got = drv.Get(context.Background(), "x.txt")
			}
			if !errors.Is(got, tc.want) {
				t.Fatalf("err = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMinIOGetRangeZeroToEndAndSelfCopy(t *testing.T) {
	var (
		mu          sync.Mutex
		gotRanges   []string
		gotPutCalls int
	)
	payload := "full-minio-content"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<LocationConstraint>us-east-1</LocationConstraint>`)
			return
		}
		switch req.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2026 15:04:05 GMT")
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			gotRanges = append(gotRanges, req.Header.Get("Range"))
			mu.Unlock()
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2026 15:04:05 GMT")
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, payload)
		case http.MethodPut:
			mu.Lock()
			gotPutCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	drv, err := New(Config{
		Endpoint:        srv.URL,
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "test-bucket",
		Location:        "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// WithRange(0, -1) 不应发 bytes=0-0（minio-go SetRange(0,0) 陷阱），应读取完整对象
	rc, err := drv.Get(ctx, "a.txt", fs.WithRange(0, -1))
	if err != nil {
		t.Fatalf("Get WithRange(0, -1): %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != payload {
		t.Fatalf("Get WithRange(0, -1) = %q, want %q", string(data), payload)
	}
	mu.Lock()
	for _, r := range gotRanges {
		if r == "bytes=0-0" {
			t.Fatalf("unexpected bytes=0-0 Range header on WithRange(0, -1)")
		}
	}
	mu.Unlock()

	// Copy(src, src) 应短路成功，不触发 S3/MinIO 的 400 InvalidRequest
	if err = drv.Copy(ctx, "a.txt", "a.txt"); err != nil {
		t.Fatalf("self Copy failed: %v", err)
	}
	mu.Lock()
	if gotPutCalls != 0 {
		t.Fatalf("self Copy issued %d PUT calls, want 0", gotPutCalls)
	}
	mu.Unlock()
}

func TestMinIOGetByteRangeHeaderAndListMultipartsFallback(t *testing.T) {
	var (
		mu       sync.Mutex
		gotRange string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		if q.Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<LocationConstraint>us-east-1</LocationConstraint>`)
			return
		}
		if q.Has("uploads") {
			w.Header().Set("Content-Type", "application/xml")
			// 模拟 MinIO 服务端：非空目录 prefix 返回空，空 prefix 返回内存缓存的活跃上传
			if q.Get("prefix") != "" {
				_, _ = io.WriteString(w, `<ListMultipartUploadsResult><Bucket>test-bucket</Bucket><IsTruncated>false</IsTruncated></ListMultipartUploadsResult>`)
				return
			}
			_, _ = io.WriteString(w, `<ListMultipartUploadsResult>
				<Bucket>test-bucket</Bucket>
				<IsTruncated>false</IsTruncated>
				<Upload><Key>tenant/mp/report.bin</Key><UploadId>up-1</UploadId><Initiated>2026-12-11T00:00:00.000Z</Initiated></Upload>
				<Upload><Key>other/mp/leak.bin</Key><UploadId>up-2</UploadId><Initiated>2026-12-11T00:00:00.000Z</Initiated></Upload>
			</ListMultipartUploadsResult>`)
			return
		}
		if req.Method == http.MethodGet {
			mu.Lock()
			gotRange = req.Header.Get("Range")
			mu.Unlock()
			w.Header().Set("Content-Length", "4")
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2026 15:04:05 GMT")
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "4567")
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	drv, err := New(Config{
		Endpoint:        srv.URL,
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "test-bucket",
		SubPath:         "tenant",
		Location:        "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	rc, err := drv.Get(ctx, "a.txt", fs.WithRange(4, 4))
	if err != nil {
		t.Fatalf("Get Range: %v", err)
	}
	b, _ := io.ReadAll(rc)
	_ = rc.Close()
	mu.Lock()
	r := gotRange
	mu.Unlock()
	if r != "bytes=4-7" || string(b) != "4567" {
		t.Fatalf("Get Range got header=%q body=%q, want bytes=4-7 / 4567", r, b)
	}

	ups, err := drv.ListMultiparts(ctx, fs.WithPrefix("mp/"))
	if err != nil {
		t.Fatalf("ListMultiparts: %v", err)
	}
	if len(ups) != 1 || ups[0].UploadID != "up-1" || ups[0].Path != "mp/report.bin" {
		t.Fatalf("ListMultiparts = %+v, want [up-1 mp/report.bin]", ups)
	}
}

func TestMinIORemoveKeysEarlyErrorDoesNotLeakGoroutine(t *testing.T) {
	drv, err := New(Config{
		Endpoint:        "127.0.0.1:9000",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "INVALID_BUCKET_NAME!",
		Location:        "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	before := runtime.NumGoroutine()
	for range 20 {
		// 无效桶名导致 RemoveObjects 未读 objectsCh 即直接返回错误，不应泄漏生产者 goroutine
		if rerr := drv.removeKeys(ctx, []string{"a.txt", "b.txt", "c.txt"}); rerr == nil {
			t.Fatal("expected error for invalid bucket name")
		}
	}
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("removeKeys leaked producer goroutines: before=%d after=%d", before, after)
	}
}
