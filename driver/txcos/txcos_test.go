package txcos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goairix/fs/v2"
)

var ecmaTable = crc64.MakeTable(crc64.ECMA)

func writeCOSError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, msg)
}

func newTestDriver(t *testing.T, srv *httptest.Server, subPath string) *Driver {
	t.Helper()
	d, err := New(Config{
		BucketURL: srv.URL,
		SecretID:  "test-sid",
		SecretKey: "test-skey",
		SubPath:   subPath,
		Transport: srv.Client().Transport,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestConfigValidationAndCopySourceStripsScheme(t *testing.T) {
	if _, err := New(Config{}); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for empty BucketURL, got %v", err)
	}
	if _, err := New(Config{BucketURL: "not-a-url"}); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for invalid BucketURL, got %v", err)
	}

	for _, raw := range []string{
		"http://example-1250000000.cos.ap-guangzhou.myqcloud.com",
		"https://example-1250000000.cos.ap-guangzhou.myqcloud.com/",
	} {
		d, err := New(Config{BucketURL: raw, SecretID: "sid", SecretKey: "sk"})
		if err != nil {
			t.Fatalf("New(%q) failed: %v", raw, err)
		}
		got := d.copySource("a/hello world.txt")
		want := "example-1250000000.cos.ap-guangzhou.myqcloud.com/a/hello%20world.txt"
		if got != want {
			t.Fatalf("copySource(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestPutZeroByteSectionReaderAndNonSeekableExactContentLength(t *testing.T) {
	var (
		mu          sync.Mutex
		gotPutLens  []int64
		gotPartLen  int64 = -1
		gotPutBody  []byte
		gotPartBody []byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method == http.MethodPut && q.Get("partNumber") != "" {
			body, _ := io.ReadAll(r.Body)
			sum := crc64.Checksum(body, ecmaTable)
			mu.Lock()
			gotPartLen = r.ContentLength
			gotPartBody = body
			mu.Unlock()
			w.Header().Set("ETag", `"part-etag-1"`)
			w.Header().Set("X-Cos-Hash-Crc64ecma", strconv.FormatUint(sum, 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodPut {
			body, _ := io.ReadAll(r.Body)
			sum := crc64.Checksum(body, ecmaTable)
			mu.Lock()
			gotPutLens = append(gotPutLens, r.ContentLength)
			gotPutBody = body
			mu.Unlock()
			w.Header().Set("ETag", `"put-etag"`)
			w.Header().Set("X-Cos-Hash-Crc64ecma", strconv.FormatUint(sum, 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := newTestDriver(t, srv, "app")
	ctx := context.Background()

	// 0 字节 io.SectionReader（历史 COS SDK 易触发异常）
	sr := io.NewSectionReader(bytes.NewReader(nil), 0, 0)
	if err := d.Put(ctx, "empty.txt", sr); err != nil {
		t.Fatalf("Put 0-byte SectionReader failed: %v", err)
	}

	// 非 seekable 流 + 无 ContentLength -> 经 fs.Upload 回调 Put 带精确 Content-Length
	payload := []byte("hello txcos v2 non-seekable")
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write(payload)
		_ = pw.Close()
	}()
	if err := d.Put(ctx, "hello.txt", pr); err != nil {
		t.Fatalf("Put non-seekable failed: %v", err)
	}

	// UploadPart 非 seekable 流 + 精确 size
	partPayload := []byte("txcos-part-bytes")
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
	if len(gotPutLens) != 2 || gotPutLens[0] != 0 || gotPutLens[1] != int64(len(payload)) {
		t.Fatalf("Put Content-Lengths = %v, want [0 %d]", gotPutLens, len(payload))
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
		copySource     string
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
			copyDirective = r.Header.Get("x-cos-metadata-directive")
			copyMetaAuthor = r.Header.Get("x-cos-meta-author")
			copySource = r.Header.Get("x-cos-copy-source")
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
	if copyDirective != "Replaced" {
		t.Fatalf("x-cos-metadata-directive = %q, want Replaced", copyDirective)
	}
	if strings.Contains(copySource, "://") {
		t.Fatalf("x-cos-copy-source must not contain scheme: %q", copySource)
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
		t.Fatalf("x-cos-meta-author = %q, want alice", copyMetaAuthor)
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
			_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>dst.bin</Key><UploadId>up-6g</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodPut && q.Get("uploadId") == "up-6g" && q.Get("partNumber") != "":
			mu.Lock()
			copyParts = append(copyParts, r.Header.Get("x-cos-copy-source-range"))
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
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>dst.bin</Key><ETag>"done-6g"</ETag></CompleteMultipartUploadResult>`))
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
  <Name>b</Name>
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
  <Name>b</Name>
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

func TestErrorMappingAndRangeBoundary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/missing"):
			writeCOSError(w, http.StatusNotFound, "NoSuchKey", "not found")
		case strings.HasSuffix(r.URL.Path, "/denied"):
			writeCOSError(w, http.StatusForbidden, "AccessDenied", "denied")
		case strings.HasSuffix(r.URL.Path, "/ranged") && r.Method == http.MethodGet:
			writeCOSError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "bad range")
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
	rc, err := d.Get(ctx, "ranged", fs.WithRange(10, 5))
	if err != nil {
		t.Fatalf("Get Offset==Size failed: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if len(data) != 0 {
		t.Fatalf("expected empty stream for Offset==Size, got %d bytes", len(data))
	}
	if _, err := d.Get(ctx, "ranged", fs.WithRange(11, 5)); !errors.Is(err, fs.ErrInvalidRange) {
		t.Fatalf("416 Offset>Size got %v, want ErrInvalidRange", err)
	}
}

func TestURLAndPresign(t *testing.T) {
	d, err := New(Config{
		BucketURL:  "https://example-1250000000.cos.ap-guangzhou.myqcloud.com",
		SecretID:   "sid",
		SecretKey:  "sk",
		SubPath:    "uploads",
		AccessMode: fs.PublicRead,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	ctx := context.Background()

	pubURL, err := d.URL(ctx, "dir/hello world.txt")
	if err != nil {
		t.Fatalf("URL failed: %v", err)
	}
	wantPub := "https://example-1250000000.cos.ap-guangzhou.myqcloud.com/uploads/dir/hello%20world.txt"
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
		!strings.Contains(getURL, "q-signature=") ||
		!strings.Contains(getURL, "response-content-disposition=") {
		t.Fatalf("unexpected signed GET URL: %q", getURL)
	}

	putURL, err := d.SignPutURL(ctx, "dir/a.txt", fs.WithExpires(5*time.Minute), fs.WithContentType("text/plain"))
	if err != nil {
		t.Fatalf("SignPutURL failed: %v", err)
	}
	if !strings.Contains(putURL, "q-signature=") {
		t.Fatalf("unexpected signed PUT URL: %q", putURL)
	}

	// 回归测试：无任何可选参数（不传 query/header 且无 SessionToken）时不能向 cos SDK 传入 typed-nil interface{}。
	priv, err := New(Config{
		BucketURL:  "https://example-1250000000.cos.ap-guangzhou.myqcloud.com",
		SecretID:   "sid",
		SecretKey:  "sk",
		SubPath:    "uploads",
		AccessMode: fs.Private,
	})
	if err != nil {
		t.Fatalf("New private failed: %v", err)
	}
	privURL, err := priv.URL(ctx, "dir/a.txt")
	if err != nil || !strings.Contains(privURL, "q-signature=") {
		t.Fatalf("Private URL() without options = (%q, %v)", privURL, err)
	}
	if parsedPriv, perr := priv.ParsePath(privURL); perr != nil || parsedPriv != "dir/a.txt" {
		t.Fatalf("Private ParsePath(%q) = (%q, %v)", privURL, parsedPriv, perr)
	}
	plainGet, err := priv.SignGetURL(ctx, "dir/a.txt")
	if err != nil || !strings.Contains(plainGet, "q-signature=") {
		t.Fatalf("SignGetURL without options = (%q, %v)", plainGet, err)
	}
	plainPut, err := priv.SignPutURL(ctx, "dir/a.txt")
	if err != nil || !strings.Contains(plainPut, "q-signature=") {
		t.Fatalf("SignPutURL without options = (%q, %v)", plainPut, err)
	}
}
