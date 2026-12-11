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
