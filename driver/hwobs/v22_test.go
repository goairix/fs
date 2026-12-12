package hwobs_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // 校验 OBS PostObject HMAC-SHA1 签名
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goairix/fs/driver/hwobs/v2"
	"github.com/goairix/fs/v2"
)

type v22RoundTripFunc func(*http.Request) (*http.Response, error)

func (f v22RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func headerCI(h http.Header, name string) string {
	for k, vals := range h {
		if strings.EqualFold(k, name) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

func TestHWOBSPostPolicyAndTagsAndStorageClass(t *testing.T) {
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
			xmlBody := `<Tagging><TagSet><Tag><Key>biz</Key><Value>obs</Value></Tag></TagSet></Tagging>`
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
			initStorageHdr = headerCI(req.Header, "x-amz-storage-class")
			xmlBody := `<InitiateMultipartUploadResult><Bucket>bkt</Bucket><Key>app/mp.bin</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Body:       io.NopCloser(strings.NewReader(xmlBody)),
				Request:    req,
			}, nil
		case req.Method == http.MethodPut:
			putStorageHdr = headerCI(req.Header, "x-amz-storage-class")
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

	drv, err := hwobs.New(hwobs.Config{
		Endpoint:        "https://obs.cn-north-4.myhuaweicloud.com",
		AccessKeyID:     "AK_OBS",
		SecretAccessKey: "SK_OBS",
		SecurityToken:   "STS_OBS",
		BucketName:      "bkt",
		SubPath:         "app",
		Transport:       rt,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err = drv.Put(ctx, "a.txt", strings.NewReader("hi"), fs.WithStorageClass(fs.StorageInfrequentAccess)); err != nil {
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

	if err = drv.SetTags(ctx, "a.txt", fs.Tags{"biz": "obs"}); err != nil {
		t.Fatalf("SetTags: %v", err)
	}
	if !strings.Contains(tagPutBody, "<Key>biz</Key>") {
		t.Fatalf("unexpected tag XML: %s", tagPutBody)
	}
	gotTags, err := drv.GetTags(ctx, "a.txt")
	if err != nil || gotTags["biz"] != "obs" {
		t.Fatalf("GetTags = (%+v, %v), want biz=obs", gotTags, err)
	}
	if err = drv.DeleteTags(ctx, "a.txt"); err != nil {
		t.Fatalf("DeleteTags: %v", err)
	}
	if !tagDeleted {
		t.Fatal("expected DELETE ?tagging")
	}

	policy, err := drv.SignPostPolicy(ctx, "uploads/a.png",
		fs.WithExpires(10*time.Minute),
		fs.WithContentLengthRange(1, 4096),
		fs.WithContentTypePrefix("image/"),
		fs.WithMetadata(fs.Metadata{"Author": "obs"}),
	)
	if err != nil {
		t.Fatalf("SignPostPolicy: %v", err)
	}
	if policy.URL != "https://bkt.obs.cn-north-4.myhuaweicloud.com" || policy.Method != "POST" {
		t.Fatalf("unexpected policy URL/Method: %+v", policy)
	}
	if policy.Fields["AccessKeyId"] != "AK_OBS" || policy.Fields["x-obs-security-token"] != "STS_OBS" || policy.Fields["x-obs-meta-author"] != "obs" || policy.Fields["Content-Type"] != "" {
		t.Fatalf("unexpected OBS fields: %+v", policy.Fields)
	}
	mac := hmac.New(sha1.New, []byte("SK_OBS"))
	_, _ = mac.Write([]byte(policy.Fields["policy"]))
	wantSig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if policy.Fields["signature"] != wantSig {
		t.Fatalf("OBS signature = %q, want %q", policy.Fields["signature"], wantSig)
	}
	decoded, err := base64.StdEncoding.DecodeString(policy.Fields["policy"])
	if err != nil || !strings.Contains(string(decoded), `"starts-with"`) {
		t.Fatalf("decoded policy invalid: %q err=%v", string(decoded), err)
	}

	if _, err = drv.SignPostPolicy(ctx, ""); !errors.Is(err, fs.ErrInvalidPath) {
		t.Fatalf("empty path err = %v, want ErrInvalidPath", err)
	}
}
