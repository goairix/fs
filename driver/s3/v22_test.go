package s3_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goairix/fs/driver/s3/v2"
	"github.com/goairix/fs/v2"
)

type v22RoundTripFunc func(*http.Request) (*http.Response, error)

func (f v22RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestS3PostPolicyAndTagsAndStorageClass(t *testing.T) {
	ctx := context.Background()
	var (
		mu             sync.Mutex
		putStorageHdr  string
		initStorageHdr string
		tagPutMD5      string
		tagPutBody     string
		tagDeleted     bool
	)

	rt := v22RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		q := req.URL.Query()
		switch {
		case req.Method == http.MethodPut && q.Has("tagging"):
			b, _ := io.ReadAll(req.Body)
			tagPutBody = string(b)
			tagPutMD5 = req.Header.Get("Content-Md5")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		case req.Method == http.MethodGet && q.Has("tagging"):
			xmlBody := `<Tagging xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><TagSet><Tag><Key>env</Key><Value>prod</Value></Tag></TagSet></Tagging>`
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

	drv, err := s3.New(s3.Config{
		Region:          "us-east-1",
		Endpoint:        "http://127.0.0.1:9000",
		AccessKeyID:     "AKIA",
		SecretAccessKey: "SECRET",
		SessionToken:    "STS",
		BucketName:      "bkt",
		SubPath:         "app",
		UsePathStyle:    true,
		Transport:       rt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. StorageClass on Put & InitMultipart
	if err = drv.Put(ctx, "file.txt", strings.NewReader("hi"), fs.WithStorageClass(fs.StorageInfrequentAccess)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if putStorageHdr != "STANDARD_IA" {
		t.Fatalf("Put X-Amz-Storage-Class = %q, want STANDARD_IA", putStorageHdr)
	}
	if _, err = drv.InitMultipart(ctx, "mp.bin", fs.WithStorageClass(fs.StorageArchive)); err != nil {
		t.Fatalf("InitMultipart: %v", err)
	}
	if initStorageHdr != "GLACIER" {
		t.Fatalf("InitMultipart X-Amz-Storage-Class = %q, want GLACIER", initStorageHdr)
	}

	// 2. Tagger (verifies Content-MD5 middleware on custom endpoint!)
	if err = drv.SetTags(ctx, "file.txt", fs.Tags{"env": "prod"}); err != nil {
		t.Fatalf("SetTags: %v", err)
	}
	if tagPutMD5 == "" {
		t.Fatal("PutObjectTagging on custom endpoint missing Content-MD5 header")
	}
	if !strings.Contains(tagPutBody, "<Key>env</Key>") || !strings.Contains(tagPutBody, "<Value>prod</Value>") {
		t.Fatalf("unexpected tag XML body: %s", tagPutBody)
	}
	gotTags, err := drv.GetTags(ctx, "file.txt")
	if err != nil || gotTags["env"] != "prod" {
		t.Fatalf("GetTags = (%+v, %v), want env=prod", gotTags, err)
	}
	if err = drv.DeleteTags(ctx, "file.txt"); err != nil {
		t.Fatalf("DeleteTags: %v", err)
	}
	if !tagDeleted {
		t.Fatal("expected DELETE ?tagging")
	}

	// 3. PostPolicySigner
	policy, err := drv.SignPostPolicy(ctx, "uploads/pic.png",
		fs.WithExpires(10*time.Minute),
		fs.WithContentLengthRange(1, 1024),
		fs.WithContentType("image/png"),
		fs.WithMetadata(fs.Metadata{"Owner": "alice"}),
		fs.WithCDNDomain("https://upload.example.com"),
	)
	if err != nil {
		t.Fatalf("SignPostPolicy: %v", err)
	}
	if policy.URL != "https://upload.example.com" || policy.Method != "POST" {
		t.Fatalf("unexpected policy URL/Method: %+v", policy)
	}
	if policy.Fields["key"] != "app/uploads/pic.png" || policy.Fields["Content-Type"] != "image/png" || policy.Fields["x-amz-meta-owner"] != "alice" {
		t.Fatalf("unexpected policy fields: %+v", policy.Fields)
	}
	decoded, err := base64.StdEncoding.DecodeString(policy.Fields["policy"])
	if err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	var doc map[string]any
	if err = json.Unmarshal(decoded, &doc); err != nil {
		t.Fatalf("unmarshal policy: %v", err)
	}
	policyStr := string(decoded)
	if !strings.Contains(policyStr, `"content-length-range"`) || !strings.Contains(policyStr, `"x-amz-meta-owner"`) {
		t.Fatalf("policy missing expected conditions: %s", policyStr)
	}

	prefixPol, err := drv.SignPostPolicy(ctx, "uploads/any.jpg", fs.WithContentTypePrefix("image/"))
	if err != nil {
		t.Fatalf("SignPostPolicy(prefix): %v", err)
	}
	if prefixPol.Fields["Content-Type"] != "" {
		t.Fatalf("prefix policy must not prefill Content-Type: %+v", prefixPol.Fields)
	}
	if _, err = drv.SignPostPolicy(ctx, ""); !errors.Is(err, fs.ErrInvalidPath) {
		t.Fatalf("empty path err = %v, want ErrInvalidPath", err)
	}
}
