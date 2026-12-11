package hwobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/fs/v2"
)

func writeOBSError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, msg)
}

func newTestDriver(t *testing.T, srv *httptest.Server, subPath string) *Driver {
	t.Helper()
	d, err := New(Config{
		Endpoint:        srv.URL,
		AccessKeyID:     "test-ak",
		SecretAccessKey: "test-sk",
		BucketName:      "test-bucket",
		SubPath:         subPath,
		UsePathStyle:    true,
		Transport:       srv.Client().Transport,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestConfigValidation(t *testing.T) {
	if _, err := New(Config{BucketName: "b"}); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for missing Endpoint, got %v", err)
	}
	if _, err := New(Config{Endpoint: "https://obs.cn-north-4.myhuaweicloud.com"}); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for missing BucketName, got %v", err)
	}
}

func TestCanceledContextMakesZeroHTTPRequests(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := newTestDriver(t, srv, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := d.Put(ctx, "a.txt", strings.NewReader("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put canceled got %v", err)
	}
	if _, err := d.Get(ctx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get canceled got %v", err)
	}
	if _, err := d.Stat(ctx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat canceled got %v", err)
	}
	if err := d.Delete(ctx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete canceled got %v", err)
	}
	if _, err := d.List(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("List canceled got %v", err)
	}
	if err := d.Copy(ctx, "a.txt", "b.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Copy canceled got %v", err)
	}
	if _, err := d.InitMultipart(ctx, "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("InitMultipart canceled got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests on canceled ctx, got %d", hits.Load())
	}
}

func TestPutAndUploadPartExactContentLength(t *testing.T) {
	var (
		mu          sync.Mutex
		gotPutLen   int64 = -1
		gotPartLen  int64 = -1
		gotPutBody  []byte
		gotPartBody []byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method == http.MethodPut && q.Get("partNumber") != "" {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotPartLen = r.ContentLength
			gotPartBody = body
			mu.Unlock()
			w.Header().Set("ETag", `"part-etag-1"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodPut {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotPutLen = r.ContentLength
			gotPutBody = body
			mu.Unlock()
			w.Header().Set("ETag", `"put-etag"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := newTestDriver(t, srv, "app")
	ctx := context.Background()

	payload := []byte("hello hwobs v2 non-seekable")
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write(payload)
		_ = pw.Close()
	}()
	if err := d.Put(ctx, "hello.txt", pr); err != nil {
		t.Fatalf("Put failed: %v", err)
	}

	partPayload := []byte("hwobs-part-bytes")
	pr2, pw2 := io.Pipe()
	go func() {
		_, _ = pw2.Write(partPayload)
		_ = pw2.Close()
	}()
	part, err := d.UploadPart(ctx, "hello.txt", "uid-1", 1, pr2, int64(len(partPayload)))
	if err != nil {
		t.Fatalf("UploadPart failed: %v", err)
	}
	if part.ETag != "part-etag-1" || part.PartNumber != 1 || part.Size != int64(len(partPayload)) {
		t.Fatalf("unexpected part: %+v", part)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotPutLen != int64(len(payload)) {
		t.Fatalf("Put Content-Length = %d, want %d", gotPutLen, len(payload))
	}
	if !bytes.Equal(gotPutBody, payload) {
		t.Fatalf("Put body mismatch: %q", gotPutBody)
	}
	if gotPartLen != int64(len(partPayload)) {
		t.Fatalf("UploadPart Content-Length = %d, want %d", gotPartLen, len(partPayload))
	}
	if !bytes.Equal(gotPartBody, partPayload) {
		t.Fatalf("UploadPart body mismatch: %q", gotPartBody)
	}
}

func TestSetMetadataPreservesSystemHeaders(t *testing.T) {
	var (
		mu             sync.Mutex
		copyCT         string
		copyCD         string
		copyCC         string
		copyDirective  string
		copyMetaAuthor string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", "12")
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Disposition", `inline; filename="a.png"`)
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.Header().Set("ETag", `"etag-1"`)
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			mu.Lock()
			copyCT = r.Header.Get("Content-Type")
			copyCD = r.Header.Get("Content-Disposition")
			copyCC = r.Header.Get("Cache-Control")
			copyDirective = r.Header.Get("x-amz-metadata-directive")
			if copyDirective == "" {
				copyDirective = r.Header.Get("x-obs-metadata-directive")
			}
			copyMetaAuthor = r.Header.Get("x-amz-meta-author")
			if copyMetaAuthor == "" {
				copyMetaAuthor = r.Header.Get("x-obs-meta-author")
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<CopyObjectResult><ETag>"etag-2"</ETag><LastModified>2026-01-01T00:00:00.000Z</LastModified></CopyObjectResult>`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	d := newTestDriver(t, srv, "")
	if err := d.SetMetadata(context.Background(), "pic.png", fs.Metadata{"Author": "alice"}); err != nil {
		t.Fatalf("SetMetadata failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if copyDirective != "REPLACE" {
		t.Fatalf("metadata-directive = %q, want REPLACE", copyDirective)
	}
	if copyCT != "image/png" {
		t.Fatalf("Content-Type not preserved: got %q", copyCT)
	}
	if copyCD != `inline; filename="a.png"` {
		t.Fatalf("Content-Disposition not preserved: got %q", copyCD)
	}
	if copyCC != "public, max-age=3600" {
		t.Fatalf("Cache-Control not preserved: got %q", copyCC)
	}
	if copyMetaAuthor != "alice" {
		t.Fatalf("meta-author = %q, want alice", copyMetaAuthor)
	}
}

func TestCopyLargeObjectUsesCopyPart(t *testing.T) {
	const sixGiB = 6 << 30
	var (
		mu          sync.Mutex
		initCalled  bool
		copyParts   []string
		completeHit bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodHead:
			w.Header().Set("Content-Length", strconv.FormatInt(sixGiB, 10))
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("ETag", `"big-etag"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && q.Has("uploads"):
			mu.Lock()
			initCalled = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><Bucket>test-bucket</Bucket><Key>dst.bin</Key><UploadId>up-6g</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut && q.Get("uploadId") == "up-6g" && q.Get("partNumber") != "":
			rng := r.Header.Get("x-amz-copy-source-range")
			if rng == "" {
				rng = r.Header.Get("x-obs-copy-source-range")
			}
			mu.Lock()
			copyParts = append(copyParts, rng)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `<CopyPartResult><LastModified>2026-01-01T00:00:00.000Z</LastModified><ETag>"part-%s"</ETag></CopyPartResult>`, q.Get("partNumber"))
		case r.Method == http.MethodPost && q.Get("uploadId") == "up-6g":
			mu.Lock()
			completeHit = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><Bucket>test-bucket</Bucket><Key>dst.bin</Key><ETag>"done-6g"</ETag></CompleteMultipartUploadResult>`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	d := newTestDriver(t, srv, "")
	if err := d.Copy(context.Background(), "src.bin", "dst.bin"); err != nil {
		t.Fatalf("Copy 6GiB failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !initCalled || !completeHit {
		t.Fatalf("expected multipart init & complete, got init=%v complete=%v", initCalled, completeHit)
	}
	wantParts := int(sixGiB / defaultCopyPartSize)
	if len(copyParts) != wantParts {
		t.Fatalf("CopyPart count = %d, want %d", len(copyParts), wantParts)
	}
	if copyParts[0] != fmt.Sprintf("bytes=0-%d", defaultCopyPartSize-1) {
		t.Fatalf("first range = %q", copyParts[0])
	}
	if copyParts[len(copyParts)-1] != fmt.Sprintf("bytes=%d-%d", sixGiB-defaultCopyPartSize, sixGiB-1) {
		t.Fatalf("last range = %q", copyParts[len(copyParts)-1])
	}
}

func TestListPaginationAndSubPathFiltering(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		marker := r.URL.Query().Get("marker")
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		if marker == "" {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>test-bucket</Name>
  <Prefix>tenant/</Prefix>
  <MaxKeys>2</MaxKeys>
  <IsTruncated>true</IsTruncated>
  <NextMarker>tenant/a.txt</NextMarker>
  <Contents><Key>tenant/a.txt</Key><Size>3</Size><ETag>"e1"</ETag><LastModified>2026-01-01T00:00:00.000Z</LastModified></Contents>
  <Contents><Key>other/leak.txt</Key><Size>9</Size><ETag>"e2"</ETag><LastModified>2026-01-01T00:00:00.000Z</LastModified></Contents>
  <CommonPrefixes><Prefix>tenant/sub/</Prefix></CommonPrefixes>
</ListBucketResult>`))
			return
		}
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult>
  <Name>test-bucket</Name>
  <Prefix>tenant/</Prefix>
  <MaxKeys>2</MaxKeys>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>tenant/b.txt</Key><Size>5</Size><ETag>"e3"</ETag><LastModified>2026-01-01T00:00:00.000Z</LastModified></Contents>
</ListBucketResult>`))
	}))
	defer srv.Close()

	d := newTestDriver(t, srv, "tenant")
	ctx := context.Background()

	p1, err := d.List(ctx, "", fs.WithLimit(2))
	if err != nil {
		t.Fatalf("List page 1 failed: %v", err)
	}
	if !p1.HasMore || p1.NextCursor != "tenant/a.txt" {
		t.Fatalf("unexpected pagination: %+v", p1)
	}
	if len(p1.Items) != 2 || p1.Items[0].Path != "a.txt" || p1.Items[1].Path != "sub" || !p1.Items[1].IsDir {
		t.Fatalf("unexpected page 1 items: %+v", p1.Items)
	}

	p2, err := d.List(ctx, "", fs.WithLimit(2), fs.WithCursor(p1.NextCursor))
	if err != nil {
		t.Fatalf("List page 2 failed: %v", err)
	}
	if p2.HasMore || len(p2.Items) != 1 || p2.Items[0].Path != "b.txt" {
		t.Fatalf("unexpected page 2: %+v", p2)
	}
}

func TestErrorMappingAndSingleByteRange(t *testing.T) {
	var (
		mu       sync.Mutex
		gotRange string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/missing"):
			writeOBSError(w, http.StatusNotFound, "NoSuchKey", "not found")
		case strings.HasSuffix(r.URL.Path, "/denied"):
			writeOBSError(w, http.StatusForbidden, "AccessDenied", "denied")
		case strings.HasSuffix(r.URL.Path, "/onebyte") && r.Method == http.MethodGet:
			mu.Lock()
			gotRange = r.Header.Get("Range")
			mu.Unlock()
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("A"))
		case strings.HasSuffix(r.URL.Path, "/ranged") && r.Method == http.MethodGet:
			writeOBSError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "bad range")
		case strings.HasSuffix(r.URL.Path, "/ranged") && r.Method == http.MethodHead:
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusOK)
		default:
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`))
		}
	}))
	defer srv.Close()

	d := newTestDriver(t, srv, "")
	ctx := context.Background()

	if _, err := d.Stat(ctx, "missing"); !errors.Is(err, fs.ErrNotFound) {
		t.Fatalf("404 Stat got %v, want ErrNotFound", err)
	}
	if _, err := d.Stat(ctx, "denied"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("403 Stat got %v, want ErrPermission", err)
	}

	// 单字节 Range (bytes=0-0)
	rc1, err := d.Get(ctx, "onebyte", fs.WithRange(0, 1))
	if err != nil {
		t.Fatalf("Get single byte failed: %v", err)
	}
	b1, _ := io.ReadAll(rc1)
	_ = rc1.Close()
	mu.Lock()
	rHdr := gotRange
	mu.Unlock()
	if rHdr != "bytes=0-0" || string(b1) != "A" {
		t.Fatalf("single byte range got header=%q body=%q", rHdr, b1)
	}

	// Offset == Size 返回空流
	rc, err := d.Get(ctx, "ranged", fs.WithRange(10, 5))
	if err != nil {
		t.Fatalf("Get Offset==Size failed: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if len(data) != 0 {
		t.Fatalf("expected empty stream for Offset==Size, got %d bytes", len(data))
	}
	// Offset > Size 返回 ErrInvalidRange
	if _, err := d.Get(ctx, "ranged", fs.WithRange(11, 5)); !errors.Is(err, fs.ErrInvalidRange) {
		t.Fatalf("416 Offset>Size got %v, want ErrInvalidRange", err)
	}
}

func TestURLAndPresign(t *testing.T) {
	d, err := New(Config{
		Endpoint:        "https://obs.cn-north-4.myhuaweicloud.com",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "my-bucket",
		SubPath:         "uploads",
		AccessMode:      fs.PublicRead,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = d.Close() }()
	ctx := context.Background()

	pubURL, err := d.URL(ctx, "dir/hello world.txt")
	if err != nil {
		t.Fatalf("URL failed: %v", err)
	}
	wantPub := "https://my-bucket.obs.cn-north-4.myhuaweicloud.com/uploads/dir/hello%20world.txt"
	if pubURL != wantPub {
		t.Fatalf("URL = %q, want %q", pubURL, wantPub)
	}

	parsed, err := d.ParsePath(pubURL)
	if err != nil || parsed != "dir/hello world.txt" {
		t.Fatalf("ParsePath = (%q, %v)", parsed, err)
	}

	getURL, err := d.SignGetURL(ctx, "dir/a.txt",
		fs.WithExpires(10*time.Minute),
		fs.WithContentDisposition(`attachment; filename="a.txt"`),
		fs.WithCDNDomain("https://cdn.example.com"),
	)
	if err != nil {
		t.Fatalf("SignGetURL failed: %v", err)
	}
	if !strings.HasPrefix(getURL, "https://cdn.example.com/uploads/dir/a.txt?") ||
		!strings.Contains(getURL, "Signature=") ||
		!strings.Contains(getURL, "response-content-disposition=") {
		t.Fatalf("unexpected signed GET URL: %q", getURL)
	}

	putURL, err := d.SignPutURL(ctx, "dir/a.txt", fs.WithExpires(5*time.Minute), fs.WithContentType("text/plain"))
	if err != nil {
		t.Fatalf("SignPutURL failed: %v", err)
	}
	if !strings.Contains(putURL, "Signature=") {
		t.Fatalf("unexpected signed PUT URL: %q", putURL)
	}
}
