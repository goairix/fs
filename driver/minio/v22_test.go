package minio_test

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goairix/fs/driver/minio/v2"
	"github.com/goairix/fs/v2"
)

type v22RoundTripFunc func(*http.Request) (*http.Response, error)

func (f v22RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMinIOPostPolicyAndTagsAndStorageClass(t *testing.T) {
	ctx := context.Background()
	var (
		mu             sync.Mutex
		putStorageHdr  string
		initStorageHdr string
		tagPutBody     string
		tagDeleted     bool
	)

	rt := v22RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		q := req.URL.Query()
		switch {
		case req.Method == http.MethodGet && q.Has("location"):
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Body:       io.NopCloser(strings.NewReader(`<LocationConstraint>us-east-1</LocationConstraint>`)),
				Request:    req,
			}, nil
		case req.Method == http.MethodPut && q.Has("tagging"):
			b, _ := io.ReadAll(req.Body)
			tagPutBody = string(b)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		case req.Method == http.MethodGet && q.Has("tagging"):
			xmlBody := `<Tagging><TagSet><Tag><Key>team</Key><Value>core</Value></Tag></TagSet></Tagging>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Body:       io.NopCloser(strings.NewReader(xmlBody)),
				Request:    req,
			}, nil
		case req.Method == http.MethodDelete && q.Has("tagging"):
			tagDeleted = true
			return &http.Response{
				StatusCode: http.StatusNoContent,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		case req.Method == http.MethodPost && q.Has("uploads"):
			initStorageHdr = req.Header.Get("X-Amz-Storage-Class")
			xmlBody := `<InitiateMultipartUploadResult><Bucket>bkt</Bucket><Key>app/mp.bin</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Body:       io.NopCloser(strings.NewReader(xmlBody)),
				Request:    req,
			}, nil
		case req.Method == http.MethodPut:
			putStorageHdr = req.Header.Get("X-Amz-Storage-Class")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"ETag": {`"etag1"`}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
	})

	drv, err := minio.New(minio.Config{
		Endpoint:        "127.0.0.1:9000",
		AccessKeyID:     "minioadmin",
		SecretAccessKey: "minioadmin",
		BucketName:      "bkt",
		Location:        "us-east-1",
		SubPath:         "app",
		Transport:       rt,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err = drv.Put(ctx, "a.txt", strings.NewReader("hi"), fs.WithStorageClass(fs.StorageStandard)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if putStorageHdr != "STANDARD" {
		t.Fatalf("Put X-Amz-Storage-Class = %q, want STANDARD", putStorageHdr)
	}
	if _, err = drv.InitMultipart(ctx, "mp.bin", fs.WithStorageClass("REDUCED_REDUNDANCY")); err != nil {
		t.Fatalf("InitMultipart: %v", err)
	}
	if initStorageHdr != "REDUCED_REDUNDANCY" {
		t.Fatalf("InitMultipart X-Amz-Storage-Class = %q, want REDUCED_REDUNDANCY", initStorageHdr)
	}

	if err = drv.SetTags(ctx, "a.txt", fs.Tags{"team": "core"}); err != nil {
		t.Fatalf("SetTags: %v", err)
	}
	if !strings.Contains(tagPutBody, "<Key>team</Key>") {
		t.Fatalf("unexpected tag XML: %s", tagPutBody)
	}
	gotTags, err := drv.GetTags(ctx, "a.txt")
	if err != nil || gotTags["team"] != "core" {
		t.Fatalf("GetTags = (%+v, %v), want team=core", gotTags, err)
	}
	if err = drv.DeleteTags(ctx, "a.txt"); err != nil {
		t.Fatalf("DeleteTags: %v", err)
	}
	if !tagDeleted {
		t.Fatal("expected DELETE ?tagging")
	}

	policy, err := drv.SignPostPolicy(ctx, "uploads/doc.pdf",
		fs.WithExpires(5*time.Minute),
		fs.WithContentLengthRange(1, 2048),
		fs.WithContentType("application/pdf"),
		fs.WithMetadata(fs.Metadata{"Author": "bob"}),
	)
	if err != nil {
		t.Fatalf("SignPostPolicy: %v", err)
	}
	if policy.Method != "POST" || policy.Fields["key"] != "app/uploads/doc.pdf" || policy.Fields["Content-Type"] != "application/pdf" || policy.Fields["x-amz-meta-author"] != "bob" {
		t.Fatalf("unexpected policy: %+v", policy)
	}
	decoded, err := base64.StdEncoding.DecodeString(policy.Fields["policy"])
	if err != nil || !strings.Contains(string(decoded), "content-length-range") {
		t.Fatalf("decoded policy invalid: %q err=%v", string(decoded), err)
	}

	prefixPol, err := drv.SignPostPolicy(ctx, "uploads/img.png", fs.WithContentTypePrefix("image/"))
	if err != nil {
		t.Fatalf("SignPostPolicy(prefix): %v", err)
	}
	if prefixPol.Fields["Content-Type"] != "" {
		t.Fatalf("prefix policy leaked Content-Type=%q into Fields", prefixPol.Fields["Content-Type"])
	}
	if _, err = drv.SignPostPolicy(ctx, ""); !errors.Is(err, fs.ErrInvalidPath) {
		t.Fatalf("empty path err = %v, want ErrInvalidPath", err)
	}
}
