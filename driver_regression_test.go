package fs_test

import (
	"context"
	"hash/crc64"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/goairix/fs"
	"github.com/goairix/fs/driver/alioss"
	"github.com/goairix/fs/driver/hwobs"
	"github.com/goairix/fs/driver/minio"
	"github.com/goairix/fs/driver/s3"
	"github.com/goairix/fs/driver/txcos"
)

var ecmaTable = crc64.MakeTable(crc64.ECMA)

func crc64Header(data []byte) string {
	return strconv.FormatUint(crc64.Checksum(data, ecmaTable), 10)
}

// nonSeekableReader hides io.Seeker so streaming upload paths are exercised.
type nonSeekableReader struct {
	r io.Reader
}

func (n nonSeekableReader) Read(p []byte) (int, error) {
	return n.r.Read(p)
}

func firstNonEmptyHeader(h http.Header, keys ...string) string {
	for _, k := range keys {
		if v := h.Get(k); v != "" {
			return v
		}
		// Some SDKs (e.g. Huawei OBS) insert non-canonical lowercase header map keys directly.
		for hk, vals := range h {
			if strings.EqualFold(hk, k) && len(vals) > 0 && vals[0] != "" {
				return vals[0]
			}
		}
	}
	return ""
}

// requireContentLength fails when a request body is sent without an exact
// Content-Length. AWS S3 and most S3-compatible services reject chunked
// uploads (501 NotImplemented / 411 MissingContentLength).
func requireContentLength(t *testing.T, req *http.Request, body []byte) {
	t.Helper()
	if len(req.TransferEncoding) > 0 || req.ContentLength != int64(len(body)) {
		t.Errorf("%s %s: Content-Length=%d Transfer-Encoding=%v, want exact length %d",
			req.Method, req.URL.Path, req.ContentLength, req.TransferEncoding, len(body))
	}
}

func decodeAWSChunked(req *http.Request, raw []byte) string {
	if req.Header.Get("X-Amz-Content-Sha256") != "STREAMING-AWS4-HMAC-SHA256-PAYLOAD" {
		return string(raw)
	}
	var out strings.Builder
	data := raw
	for len(data) > 0 {
		idx := strings.Index(string(data), "\r\n")
		if idx < 0 {
			break
		}
		headerLine := string(data[:idx])
		sizeHex := strings.SplitN(headerLine, ";", 2)[0]
		size, err := strconv.ParseInt(sizeHex, 16, 64)
		if err != nil || size == 0 {
			break
		}
		data = data[idx+2:]
		if int64(len(data)) < size {
			break
		}
		out.Write(data[:size])
		data = data[size:]
		if strings.HasPrefix(string(data), "\r\n") {
			data = data[2:]
		}
	}
	return out.String()
}

func TestCloudSetMetadataSelfCopyAndDirective(t *testing.T) {
	for _, driver := range cloudDrivers {
		t.Run(driver.name, func(t *testing.T) {
			copyCalls := 0
			transport := multipartTransport(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				if q.Has("location") {
					return multipartResponse(req, 200, "<LocationConstraint>us-east-1</LocationConstraint>"), nil
				}
				if req.Method == http.MethodHead {
					return multipartResponse(req, 200, ""), nil
				}
				if req.Method == http.MethodPut {
					copyCalls++
					if !strings.HasSuffix(req.URL.Path, "/tenant/doc.txt") {
						t.Errorf("PUT path = %q, want suffix /tenant/doc.txt", req.URL.Path)
					}
					if strings.Contains(req.URL.Path, "_tmp") {
						t.Errorf("unexpected _tmp key in path %q", req.URL.Path)
					}

					var copySrc, directive, metaVal string
					switch driver.name {
					case "alioss":
						copySrc = req.Header.Get("X-Oss-Copy-Source")
						directive = req.Header.Get("X-Oss-Metadata-Directive")
						metaVal = req.Header.Get("X-Oss-Meta-Author")
					case "hwobs":
						copySrc = firstNonEmptyHeader(req.Header, "X-Obs-Copy-Source", "X-Amz-Copy-Source")
						directive = firstNonEmptyHeader(req.Header, "X-Obs-Metadata-Directive", "X-Amz-Metadata-Directive")
						metaVal = firstNonEmptyHeader(req.Header, "X-Obs-Meta-Author", "X-Amz-Meta-Author")
					case "txcos":
						copySrc = req.Header.Get("X-Cos-Copy-Source")
						directive = req.Header.Get("X-Cos-Metadata-Directive")
						metaVal = req.Header.Get("X-Cos-Meta-Author")
					default:
						copySrc = req.Header.Get("X-Amz-Copy-Source")
						directive = req.Header.Get("X-Amz-Metadata-Directive")
						metaVal = req.Header.Get("X-Amz-Meta-Author")
					}
					unescapedSrc, _ := url.PathUnescape(copySrc)
					if !strings.Contains(unescapedSrc, "tenant/doc.txt") || strings.Contains(unescapedSrc, "://") {
						t.Errorf("copy source = %q (unescaped %q), want tenant/doc.txt without scheme", copySrc, unescapedSrc)
					}
					if directive != "REPLACE" && directive != "Replaced" {
						t.Errorf("metadata directive = %q, want REPLACE/Replaced", directive)
					}
					if metaVal != "alice" {
						t.Errorf("custom metadata author = %q, want alice", metaVal)
					}
					return multipartResponse(req, 200, `<CopyObjectResult><ETag>"abc"</ETag></CopyObjectResult>`), nil
				}
				t.Errorf("unexpected request: %s %s", req.Method, req.URL)
				return multipartResponse(req, 400, ""), nil
			})

			backend, err := driver.new("http://127.0.0.1:9000", "tenant", transport)
			if err != nil {
				t.Fatal(err)
			}
			if err := backend.SetMetadata(context.Background(), "doc.txt", fs.Metadata{"author": "alice"}); err != nil {
				t.Fatal(err)
			}
			if copyCalls != 1 {
				t.Fatalf("copyCalls = %d, want 1", copyCalls)
			}
		})
	}
}

func TestCloudOpenFileReadWriteSemantics(t *testing.T) {
	for _, driver := range cloudDrivers {
		t.Run(driver.name, func(t *testing.T) {
			var putCalls int
			var lastPutPath string
			var lastPutBody string

			transport := multipartTransport(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				if q.Has("location") {
					return multipartResponse(req, 200, "<LocationConstraint>us-east-1</LocationConstraint>"), nil
				}
				if req.Method == http.MethodHead {
					resp := multipartResponse(req, 200, "")
					resp.Header.Set("Last-Modified", "Mon, 02 Jan 2026 15:04:05 GMT")
					resp.Header.Set("Content-Length", "21")
					resp.Header.Set("ETag", `"etag-get"`)
					return resp, nil
				}
				switch req.Method {
				case http.MethodGet:
					if !strings.HasSuffix(req.URL.Path, "/tenant/note.txt") {
						t.Errorf("GET path = %q, want suffix /tenant/note.txt", req.URL.Path)
					}
					resp := multipartResponse(req, 200, "hello streaming world")
					resp.Header.Set("Content-Type", "text/plain")
					resp.Header.Set("Last-Modified", "Mon, 02 Jan 2026 15:04:05 GMT")
					resp.Header.Set("ETag", `"etag-get"`)
					return resp, nil
				case http.MethodPut:
					putCalls++
					lastPutPath = req.URL.Path
					b, _ := io.ReadAll(req.Body)
					requireContentLength(t, req, b)
					lastPutBody = decodeAWSChunked(req, b)
					resp := multipartResponse(req, 200, "")
					resp.Header.Set("ETag", `"etag-1"`)
					resp.Header.Set("X-Cos-Hash-Crc64ecma", crc64Header(b))
					return resp, nil
				default:
					t.Errorf("unexpected request: %s %s", req.Method, req.URL)
					return multipartResponse(req, 400, ""), nil
				}
			})

			backend, err := driver.new("http://127.0.0.1:9000", "tenant", transport)
			if err != nil {
				t.Fatal(err)
			}

			// 1. O_RDWR read-only usage (small chunks to catch premature body close) must NOT PUT on Close.
			rw, err := backend.OpenFile(context.Background(), "note.txt", os.O_RDWR, 0644)
			if err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 5)
			var collected strings.Builder
			for {
				n, rerr := rw.Read(buf)
				if n > 0 {
					collected.Write(buf[:n])
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					t.Fatalf("Read failed: %v", rerr)
				}
			}
			if collected.String() != "hello streaming world" {
				t.Fatalf("read = %q, want %q", collected.String(), "hello streaming world")
			}
			if err = rw.Close(); err != nil {
				t.Fatal(err)
			}
			if putCalls != 0 {
				t.Fatalf("read-only O_RDWR triggered %d PUT(s), want 0", putCalls)
			}

			// 2. O_WRONLY must reject Read and PUT to SubPath-scoped key on Close.
			wo, err := backend.OpenFile(context.Background(), "note.txt", os.O_WRONLY, 0644)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = wo.Read(make([]byte, 4)); err == nil {
				t.Fatal("O_WRONLY Read succeeded, want error")
			}
			if _, err = wo.Write([]byte("updated")); err != nil {
				t.Fatal(err)
			}
			if err = wo.Close(); err != nil {
				t.Fatal(err)
			}
			if putCalls != 1 || !strings.HasSuffix(lastPutPath, "/tenant/note.txt") || lastPutBody != "updated" {
				t.Fatalf("O_WRONLY putCalls=%d path=%q body=%q", putCalls, lastPutPath, lastPutBody)
			}
		})
	}
}

func TestCloudStreamingUploadAndInitMultipartMetadata(t *testing.T) {
	for _, driver := range cloudDrivers {
		t.Run(driver.name, func(t *testing.T) {
			var gotBody, gotCT, gotCD, gotMeta string
			var initMeta, initCD string

			readMeta := func(h http.Header) string {
				switch driver.name {
				case "alioss":
					return h.Get("X-Oss-Meta-Trace")
				case "hwobs":
					return firstNonEmptyHeader(h, "X-Obs-Meta-Trace", "X-Amz-Meta-Trace")
				case "txcos":
					return h.Get("X-Cos-Meta-Trace")
				default:
					return h.Get("X-Amz-Meta-Trace")
				}
			}

			transport := multipartTransport(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				if q.Has("location") {
					return multipartResponse(req, 200, "<LocationConstraint>us-east-1</LocationConstraint>"), nil
				}
				if req.Method == http.MethodHead {
					return multipartResponse(req, 200, ""), nil
				}
				if req.Method == http.MethodPut {
					b, _ := io.ReadAll(req.Body)
					requireContentLength(t, req, b)
					gotBody = decodeAWSChunked(req, b)
					if ct := req.Header.Get("Content-Type"); ct != "" {
						gotCT = ct
					}
					if cd := req.Header.Get("Content-Disposition"); cd != "" {
						gotCD = cd
					}
					if m := readMeta(req.Header); m != "" {
						gotMeta = m
					}
					resp := multipartResponse(req, 200, "")
					resp.Header.Set("ETag", `"etag-upload"`)
					resp.Header.Set("X-Cos-Hash-Crc64ecma", crc64Header(b))
					return resp, nil
				}
				if req.Method == http.MethodPost && q.Has("uploads") {
					// Note: MinIO streams unknown-size PutObject via multipart upload.
					if strings.HasSuffix(req.URL.Path, "/tenant/small.txt") {
						gotCT = req.Header.Get("Content-Type")
						gotCD = req.Header.Get("Content-Disposition")
						gotMeta = readMeta(req.Header)
					} else {
						initCD = req.Header.Get("Content-Disposition")
						initMeta = readMeta(req.Header)
					}
					return multipartResponse(req, 200, "<InitiateMultipartUploadResult><Bucket>test-bucket</Bucket><Key>tenant/big.bin</Key><UploadId>up-1</UploadId></InitiateMultipartUploadResult>"), nil
				}
				if req.Method == http.MethodPost && q.Get("uploadId") != "" {
					return multipartResponse(req, 200, `<CompleteMultipartUploadResult><Bucket>test-bucket</Bucket><Key>tenant/small.txt</Key><ETag>"etag-complete"</ETag></CompleteMultipartUploadResult>`), nil
				}
				t.Errorf("unexpected request: %s %s", req.Method, req.URL)
				return multipartResponse(req, 400, ""), nil
			})

			backend, err := driver.new("http://127.0.0.1:9000", "tenant", transport)
			if err != nil {
				t.Fatal(err)
			}

			opts := []fs.Option{
				fs.WithContentType("text/plain"),
				fs.WithContentDisposition("inline"),
				fs.WithMetadata(fs.Metadata{"trace": "req-42"}),
			}
			if err = backend.Uploader().Upload(context.Background(), "small.txt", nonSeekableReader{r: strings.NewReader("stream-payload")}, opts...); err != nil {
				t.Fatalf("Upload failed: %v", err)
			}
			if gotBody != "stream-payload" || gotCT != "text/plain" || gotCD != "inline" || gotMeta != "req-42" {
				t.Fatalf("upload mismatch: body=%q ct=%q cd=%q meta=%q", gotBody, gotCT, gotCD, gotMeta)
			}

			uploadID, err := backend.Uploader().InitMultipartUpload(context.Background(), "big.bin", opts...)
			if err != nil || uploadID != "up-1" {
				t.Fatalf("InitMultipartUpload id=%q err=%v", uploadID, err)
			}
			if initCD != "inline" || initMeta != "req-42" {
				t.Fatalf("init multipart headers: cd=%q meta=%q", initCD, initMeta)
			}
		})
	}
}

func TestCloudListUploadedPartsPagination(t *testing.T) {
	for _, driver := range cloudDrivers {
		t.Run(driver.name, func(t *testing.T) {
			pages := 0
			transport := multipartTransport(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				if q.Has("location") {
					return multipartResponse(req, 200, "<LocationConstraint>us-east-1</LocationConstraint>"), nil
				}
				if req.Method == http.MethodHead {
					return multipartResponse(req, 200, ""), nil
				}
				if req.Method == http.MethodGet && q.Get("uploadId") == "up-1" {
					pages++
					if pages == 1 {
						body := `<ListPartsResult><Bucket>test-bucket</Bucket><Key>tenant/big.bin</Key><UploadId>up-1</UploadId><PartNumberMarker>0</PartNumberMarker><NextPartNumberMarker>1</NextPartNumberMarker><MaxParts>1</MaxParts><IsTruncated>true</IsTruncated><Part><PartNumber>1</PartNumber><ETag>"e1"</ETag><Size>100</Size></Part></ListPartsResult>`
						return multipartResponse(req, 200, body), nil
					}
					if q.Get("part-number-marker") != "1" {
						t.Errorf("page 2 part-number-marker = %q, want 1", q.Get("part-number-marker"))
					}
					body := `<ListPartsResult><Bucket>test-bucket</Bucket><Key>tenant/big.bin</Key><UploadId>up-1</UploadId><PartNumberMarker>1</PartNumberMarker><NextPartNumberMarker>2</NextPartNumberMarker><MaxParts>1</MaxParts><IsTruncated>false</IsTruncated><Part><PartNumber>2</PartNumber><ETag>"e2"</ETag><Size>200</Size></Part></ListPartsResult>`
					return multipartResponse(req, 200, body), nil
				}
				t.Errorf("unexpected request: %s %s", req.Method, req.URL)
				return multipartResponse(req, 400, ""), nil
			})

			backend, err := driver.new("http://127.0.0.1:9000", "tenant", transport)
			if err != nil {
				t.Fatal(err)
			}
			parts, err := backend.Uploader().ListUploadedParts(context.Background(), "big.bin", "up-1")
			if err != nil {
				t.Fatal(err)
			}
			if pages != 2 || len(parts) != 2 {
				t.Fatalf("pages=%d parts=%+v, want 2 pages and 2 parts", pages, parts)
			}
			if parts[0].PartNumber != 1 || parts[0].Size != 100 || parts[1].PartNumber != 2 || parts[1].Size != 200 {
				t.Fatalf("unexpected parts: %+v", parts)
			}
		})
	}
}

func TestCloudGetMimeTypeFallbackAndSubPath(t *testing.T) {
	for _, driver := range cloudDrivers {
		t.Run(driver.name, func(t *testing.T) {
			transport := multipartTransport(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				if q.Has("location") {
					return multipartResponse(req, 200, "<LocationConstraint>us-east-1</LocationConstraint>"), nil
				}
				if req.Method == http.MethodHead && (req.URL.Path == "/test-bucket" || req.URL.Path == "/test-bucket/" || req.URL.Path == "/") {
					return multipartResponse(req, 200, ""), nil
				}
				if !strings.HasSuffix(req.URL.Path, "/tenant/hello.txt") {
					t.Errorf("%s path = %q, want suffix /tenant/hello.txt", req.Method, req.URL.Path)
				}
				if req.Method == http.MethodHead {
					resp := multipartResponse(req, 200, "")
					resp.Header.Del("Content-Type")
					resp.Header.Set("Content-Length", "11")
					resp.Header.Set("Last-Modified", "Mon, 02 Jan 2026 15:04:05 GMT")
					resp.Header.Set("ETag", `"etag-mime"`)
					return resp, nil
				}
				if req.Method == http.MethodGet {
					resp := multipartResponse(req, 200, "hello world")
					resp.Header.Del("Content-Type")
					resp.Header.Set("Last-Modified", "Mon, 02 Jan 2026 15:04:05 GMT")
					resp.Header.Set("ETag", `"etag-mime"`)
					return resp, nil
				}
				t.Errorf("unexpected request: %s %s", req.Method, req.URL)
				return multipartResponse(req, 400, ""), nil
			})

			backend, err := driver.new("http://127.0.0.1:9000", "tenant", transport)
			if err != nil {
				t.Fatal(err)
			}
			mimeType, err := backend.GetMimeType(context.Background(), "hello.txt")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(mimeType, "text/plain") {
				t.Fatalf("GetMimeType = %q, want text/plain*", mimeType)
			}
		})
	}
}

func TestS3DirectoryFileInfoSizeDoesNotPanic(t *testing.T) {
	transport := multipartTransport(func(req *http.Request) (*http.Response, error) {
		body := `<ListBucketResult><Name>test-bucket</Name><IsTruncated>false</IsTruncated><CommonPrefixes><Prefix>dir/</Prefix></CommonPrefixes></ListBucketResult>`
		return multipartResponse(req, 200, body), nil
	})
	backend, err := s3.New(s3.Config{
		Endpoint: "http://127.0.0.1:9000", Region: "us-east-1", BucketName: "test-bucket",
		AccessKeyID: "test", SecretAccessKey: "secret", Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	items, err := backend.List(context.Background(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items=%v err=%v", items, err)
	}
	if !items[0].IsDir() || items[0].Size() != 0 {
		t.Fatalf("dir FileInfo: isDir=%v size=%d", items[0].IsDir(), items[0].Size())
	}
}

func TestAccessURLsAndRelativePathFixes(t *testing.T) {
	ctx := context.Background()

	// MinIO Private + UseSSL: false must not return empty string.
	minioTransport := multipartTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Has("location") {
			return multipartResponse(req, 200, "<LocationConstraint>us-east-1</LocationConstraint>"), nil
		}
		return multipartResponse(req, 200, ""), nil
	})
	minioFS, err := minio.New(minio.Config{
		Endpoint: "127.0.0.1:9000", AccessKeyID: "test", SecretAccessKey: "secret",
		UseSSL: false, BucketName: "assets", AccessMode: fs.Private, Transport: minioTransport,
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := minioFS.FullUrl(ctx, "a/b.txt")
	if err != nil || u == "" || !strings.HasPrefix(u, "http://127.0.0.1:9000/assets/a/b.txt") {
		t.Fatalf("minio Private non-SSL FullUrl = %q, err=%v", u, err)
	}
	rel, err := minioFS.RelativePath(ctx, "http://127.0.0.1:9000/assets/assets/file.txt")
	if err != nil || rel != "assets/file.txt" {
		t.Fatalf("minio RelativePath = %q, err=%v", rel, err)
	}

	// S3 endpoint with https:// scheme must not double scheme, and RelativePath must only trim bucket prefix.
	s3FS, err := s3.New(s3.Config{
		Endpoint: "https://s3.example.com", Region: "us-east-1", BucketName: "media",
		AccessKeyID: "test", SecretAccessKey: "secret", UsePathStyle: true, AccessMode: fs.PublicRead,
	})
	if err != nil {
		t.Fatal(err)
	}
	s3URL, err := s3FS.FullUrl(ctx, "media/pic.png")
	if err != nil || s3URL != "https://s3.example.com/media/media/pic.png" {
		t.Fatalf("s3 FullUrl = %q, err=%v", s3URL, err)
	}
	s3Rel, err := s3FS.RelativePath(ctx, s3URL)
	if err != nil || s3Rel != "media/pic.png" {
		t.Fatalf("s3 RelativePath = %q, err=%v", s3Rel, err)
	}

	// RelativePath must surface url.Parse errors on AliOSS, HWOBS, TxCOS, S3, MinIO.
	aliFS, err := alioss.New(alioss.Config{Endpoint: "https://oss-cn-hangzhou.aliyuncs.com", BucketName: "test-bucket", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	obsFS, err := hwobs.New(hwobs.Config{Endpoint: "https://obs.cn-north-4.myhuaweicloud.com", BucketName: "test-bucket", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	cosFS, err := txcos.New(txcos.Config{BucketURL: "https://example-123.cos.ap-guangzhou.myqcloud.com", SecretID: "k", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		f    fs.FileSystem
	}{
		{"alioss", aliFS},
		{"hwobs", obsFS},
		{"txcos", cosFS},
		{"s3", s3FS},
		{"minio", minioFS},
	} {
		if _, err := tc.f.RelativePath(ctx, "://bad-url"); err == nil {
			t.Errorf("%s RelativePath accepted invalid URL", tc.name)
		}
	}
}

func TestTxcosListModTimeRFC3339(t *testing.T) {
	transport := multipartTransport(func(req *http.Request) (*http.Response, error) {
		body := `<ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated><Contents><Key>a.txt</Key><LastModified>2026-11-21T01:02:03.000Z</LastModified><Size>12</Size></Contents></ListBucketResult>`
		return multipartResponse(req, 200, body), nil
	})
	cosFS, err := txcos.New(txcos.Config{
		BucketURL: "http://127.0.0.1:9000", SecretID: "k", SecretKey: "s", Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	items, err := cosFS.List(context.Background(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items=%v err=%v", items, err)
	}
	if items[0].ModTime().IsZero() {
		t.Fatal("txcos ModTime() is zero for RFC3339 List response")
	}
}

func TestTxcosUploadEmptySectionReader(t *testing.T) {
	var gotBody []byte
	transport := multipartTransport(func(req *http.Request) (*http.Response, error) {
		gotBody, _ = io.ReadAll(req.Body)
		resp := multipartResponse(req, 200, "")
		resp.Header.Set("ETag", `"empty-etag"`)
		resp.Header.Set("X-Cos-Hash-Crc64ecma", crc64Header(gotBody))
		return resp, nil
	})
	cosFS, err := txcos.New(txcos.Config{
		BucketURL: "http://127.0.0.1:9000", SecretID: "k", SecretKey: "s", Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	emptySeeker := io.NewSectionReader(strings.NewReader(""), 0, 0)
	if err := cosFS.Uploader().Upload(context.Background(), "empty.txt", emptySeeker); err != nil {
		t.Fatalf("empty SectionReader upload failed: %v", err)
	}
	if len(gotBody) != 0 {
		t.Fatalf("uploaded body len = %d, want 0", len(gotBody))
	}
}
