package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type nonSeekableReader struct{ r io.Reader }

func (n nonSeekableReader) Read(p []byte) (int, error) { return n.r.Read(p) }

func xmlResp(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        http.Header{"Content-Type": {"application/xml"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

func TestS3PutNonSeekable6MiBSendsExactContentLengthAndNoChecksum(t *testing.T) {
	var (
		mu       sync.Mutex
		putCount int
		sawBadCL bool
		sawCsum  bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		for k := range req.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-amz-checksum-") {
				mu.Lock()
				sawCsum = true
				mu.Unlock()
			}
		}
		q := req.URL.Query()
		switch {
		case req.Method == http.MethodPost && q.Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>big.bin</Key><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`)
		case req.Method == http.MethodPut:
			body, _ := io.ReadAll(req.Body)
			mu.Lock()
			putCount++
			if len(req.TransferEncoding) > 0 || req.ContentLength != int64(len(body)) {
				sawBadCL = true
				t.Errorf("PUT %s: ContentLength=%d TransferEncoding=%v body=%d", req.URL, req.ContentLength, req.TransferEncoding, len(body))
			}
			mu.Unlock()
			w.Header().Set("ETag", `"etag-1"`)
			w.WriteHeader(http.StatusOK)
		case req.Method == http.MethodPost && q.Get("uploadId") == "up-1":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>big.bin</Key><ETag>"done"</ETag></CompleteMultipartUploadResult>`)
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	drv, err := New(Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "b",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 6 MiB non-seekable stream fits within default 8 MiB part -> single Put with exact Content-Length
	payload := bytes.Repeat([]byte("A"), 6<<20)
	if err = drv.Put(context.Background(), "big.bin", nonSeekableReader{r: bytes.NewReader(payload)}); err != nil {
		t.Fatalf("Put 6MiB non-seekable: %v", err)
	}
	if putCount != 1 || sawBadCL {
		t.Fatalf("putCount=%d sawBadCL=%v, want 1 and false", putCount, sawBadCL)
	}
	if sawCsum {
		t.Fatal("custom Endpoint request unexpectedly carried x-amz-checksum-* header")
	}

	// 10 MiB non-seekable stream exceeds 8 MiB -> auto multipart, every UploadPart carries exact Content-Length
	bigPayload := bytes.Repeat([]byte("B"), 10<<20)
	if err = drv.Put(context.Background(), "bigger.bin", nonSeekableReader{r: bytes.NewReader(bigPayload)}); err != nil {
		t.Fatalf("Put 10MiB non-seekable: %v", err)
	}
	if putCount != 3 || sawBadCL {
		t.Fatalf("after 10MiB putCount=%d sawBadCL=%v, want 3 and false", putCount, sawBadCL)
	}
}

func TestS3SetMetadataPreservesContentType(t *testing.T) {
	var copyDirective, copyCT, copyMeta string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case http.MethodHead:
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Disposition", "inline")
			w.Header().Set("Content-Length", "128")
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			copyDirective = req.Header.Get("X-Amz-Metadata-Directive")
			copyCT = req.Header.Get("Content-Type")
			copyMeta = req.Header.Get("X-Amz-Meta-Author")
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CopyObjectResult><ETag>"e2"</ETag></CopyObjectResult>`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	drv, err := New(Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "b",
		SubPath:         "tenant",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = drv.SetMetadata(context.Background(), "doc.pdf", fs.Metadata{"Author": "alice"}); err != nil {
		t.Fatal(err)
	}
	if copyDirective != "REPLACE" || copyCT != "application/pdf" || copyMeta != "alice" {
		t.Fatalf("directive=%q ct=%q meta=%q, want REPLACE / application/pdf / alice", copyDirective, copyCT, copyMeta)
	}
}

func TestS3CopyAbove5GiBUsesUploadPartCopy(t *testing.T) {
	const sixGiB = 6 << 30
	var (
		mu             sync.Mutex
		partCopyRanges []string
		singleCopySeen bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		switch {
		case req.Method == http.MethodHead:
			w.Header().Set("Content-Length", strconv.FormatInt(sixGiB, 10))
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
		case req.Method == http.MethodPost && q.Has("uploads"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>dst.bin</Key><UploadId>up-copy</UploadId></InitiateMultipartUploadResult>`)
		case req.Method == http.MethodPut && q.Get("uploadId") == "up-copy":
			mu.Lock()
			partCopyRanges = append(partCopyRanges, req.Header.Get("X-Amz-Copy-Source-Range"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CopyPartResult><ETag>"pe"</ETag></CopyPartResult>`)
		case req.Method == http.MethodPut:
			singleCopySeen = true
			w.WriteHeader(http.StatusOK)
		case req.Method == http.MethodPost && q.Get("uploadId") == "up-copy":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>dst.bin</Key><ETag>"done"</ETag></CompleteMultipartUploadResult>`)
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	drv, err := New(Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "b",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = drv.Copy(context.Background(), "src.bin", "dst.bin"); err != nil {
		t.Fatalf("Copy 6GiB: %v", err)
	}
	if singleCopySeen {
		t.Fatal("6 GiB copy used single CopyObject instead of UploadPartCopy")
	}
	if len(partCopyRanges) < 2 {
		t.Fatalf("expected multiple UploadPartCopy calls, got %d", len(partCopyRanges))
	}
	if !strings.HasPrefix(partCopyRanges[0], "bytes=0-") {
		t.Fatalf("first part range = %q", partCopyRanges[0])
	}
	if !strings.HasSuffix(partCopyRanges[len(partCopyRanges)-1], fmt.Sprintf("-%d", sixGiB-1)) {
		t.Fatalf("last part range = %q", partCopyRanges[len(partCopyRanges)-1])
	}
}

func TestS3ErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
		want   error
	}{
		{"NoSuchKey", 404, "NoSuchKey", fs.ErrNotFound},
		{"AccessDenied", 403, "AccessDenied", fs.ErrPermission},
		{"InvalidRange", 416, "InvalidRange", fs.ErrInvalidRange},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet && req.URL.Query().Has("list-type") {
					return xmlResp(req, 200, `<ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated></ListBucketResult>`), nil
				}
				return xmlResp(req, tc.status, fmt.Sprintf(`<Error><Code>%s</Code><Message>err</Message></Error>`, tc.code)), nil
			})
			drv, err := New(Config{
				Region:          "us-east-1",
				Endpoint:        "http://127.0.0.1:9000",
				AccessKeyID:     "ak",
				SecretAccessKey: "sk",
				BucketName:      "b",
				UsePathStyle:    true,
				Transport:       transport,
			})
			if err != nil {
				t.Fatal(err)
			}
			var gotErr error
			if tc.code == "InvalidRange" {
				_, gotErr = drv.Get(context.Background(), "x.txt", fs.WithRange(100, 10))
			} else {
				_, gotErr = drv.Get(context.Background(), "x.txt")
			}
			if !errors.Is(gotErr, tc.want) {
				t.Fatalf("err = %v, want %v", gotErr, tc.want)
			}
		})
	}
}

func TestS3CustomTransportRedirectsAndCredentials(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			requests := 0
			drv, err := New(Config{
				Endpoint:        "https://s3.example.com",
				Region:          "us-east-1",
				BucketName:      "b",
				AccessKeyID:     "ak",
				SecretAccessKey: "sk",
				SessionToken:    "secret-token",
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					requests++
					if requests == 1 {
						resp := xmlResp(req, status, "")
						resp.Header.Set("Location", "https://other.example.net/redirected")
						return resp, nil
					}
					if req.Header.Get("X-Amz-Security-Token") != "" {
						t.Errorf("cross-host redirect leaked X-Amz-Security-Token")
					}
					return xmlResp(req, 200, `<InitiateMultipartUploadResult><UploadId>u1</UploadId></InitiateMultipartUploadResult>`), nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			id, err := drv.InitMultipart(context.Background(), "f.bin")
			if status == 307 || status == 308 {
				if err != nil || id != "u1" || requests != 2 {
					t.Fatalf("status=%d id=%q err=%v requests=%d", status, id, err, requests)
				}
			} else if err == nil || requests != 1 {
				t.Fatalf("status=%d should reject redirect: id=%q err=%v requests=%d", status, id, err, requests)
			}
		})
	}
}

func TestS3URLSignAndParsePath(t *testing.T) {
	drv, err := New(Config{
		Region:          "us-east-1",
		Endpoint:        "https://s3.example.com",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "media",
		SubPath:         "/tenant/",
		UsePathStyle:    true,
		AccessMode:      fs.PublicRead,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	u, err := drv.URL(ctx, "media/pic.png")
	if err != nil || u != "https://s3.example.com/media/tenant/media/pic.png" {
		t.Fatalf("URL = (%q, %v)", u, err)
	}
	parsed, err := drv.ParsePath(u)
	if err != nil || parsed != "media/pic.png" {
		t.Fatalf("ParsePath = (%q, %v), want media/pic.png", parsed, err)
	}
	putURL, err := drv.SignPutURL(ctx, "uploads/a.txt", fs.WithExpires(5*time.Minute), fs.WithContentType("text/plain"))
	if err != nil || !strings.Contains(putURL, "X-Amz-Signature=") {
		t.Fatalf("SignPutURL = (%q, %v)", putURL, err)
	}
}

func TestS3DeleteBatchSendsContentMD5OnCustomEndpoint(t *testing.T) {
	var (
		gotMD5   string
		gotCRC32 string
		gotAlgo  string
		gotBody  []byte
	)
	drv, err := New(Config{
		Region:          "us-east-1",
		Endpoint:        "https://minio.example.com",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		BucketName:      "b",
		UsePathStyle:    true,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotMD5 = req.Header.Get("Content-MD5")
			gotCRC32 = req.Header.Get("X-Amz-Checksum-Crc32")
			gotAlgo = req.Header.Get("X-Amz-Sdk-Checksum-Algorithm")
			gotBody, _ = io.ReadAll(req.Body)
			return xmlResp(req, 200, `<DeleteResult></DeleteResult>`), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = drv.DeleteBatch(context.Background(), []string{"a.txt", "b.txt"}); err != nil {
		t.Fatalf("DeleteBatch failed: %v", err)
	}
	wantSum := md5.Sum(gotBody)
	wantMD5 := base64.StdEncoding.EncodeToString(wantSum[:])
	if gotMD5 != wantMD5 {
		t.Fatalf("Content-MD5 = %q, want %q", gotMD5, wantMD5)
	}
	if gotCRC32 != "" || gotAlgo != "" {
		t.Fatalf("unexpected CRC32 headers on custom endpoint: crc32=%q algo=%q", gotCRC32, gotAlgo)
	}
}
