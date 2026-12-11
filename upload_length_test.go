package fs_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestCloudUploadPartNonSeekableSendsContentLength pins the v0.3.14 fix:
// UploadPart with a non-seekable reader must still send an exact
// Content-Length, otherwise real S3-compatible services reject the part.
func TestCloudUploadPartNonSeekableSendsContentLength(t *testing.T) {
	const payload = "part-payload-0001"
	for _, driver := range cloudDrivers {
		t.Run(driver.name, func(t *testing.T) {
			var gotBody string
			transport := multipartTransport(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				if q.Has("location") {
					return multipartResponse(req, 200, "<LocationConstraint>us-east-1</LocationConstraint>"), nil
				}
				if req.Method == http.MethodHead {
					return multipartResponse(req, 200, ""), nil
				}
				if req.Method == http.MethodPut && q.Get("uploadId") == "up-1" {
					b, _ := io.ReadAll(req.Body)
					requireContentLength(t, req, b)
					gotBody = decodeAWSChunked(req, b)
					resp := multipartResponse(req, 200, "")
					resp.Header.Set("ETag", `"etag-part-1"`)
					resp.Header.Set("X-Cos-Hash-Crc64ecma", crc64Header(b))
					return resp, nil
				}
				t.Errorf("unexpected request: %s %s", req.Method, req.URL)
				return multipartResponse(req, 400, ""), nil
			})

			backend, err := driver.new("http://127.0.0.1:9000", "tenant", transport)
			if err != nil {
				t.Fatal(err)
			}
			etag, err := backend.Uploader().UploadPart(context.Background(), "big.bin", "up-1", 1,
				nonSeekableReader{r: strings.NewReader(payload)})
			if err != nil {
				t.Fatalf("UploadPart failed: %v", err)
			}
			if etag == "" {
				t.Fatal("UploadPart returned empty ETag")
			}
			if gotBody != payload {
				t.Fatalf("part body = %q, want %q", gotBody, payload)
			}
		})
	}
}
