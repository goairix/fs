package alioss_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goairix/fs/driver/alioss/v2"
	"github.com/goairix/fs/v2"
)

type v22RoundTripFunc func(*http.Request) (*http.Response, error)

func (f v22RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAliOSSPostPolicyAndTagsAndStorageClass(t *testing.T) {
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
			xmlBody := `<Tagging><TagSet><Tag><Key>k1</Key><Value>v1</Value></Tag></TagSet></Tagging>`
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
			initStorageHdr = req.Header.Get("X-Oss-Storage-Class")
			xmlBody := `<InitiateMultipartUploadResult><Bucket>bkt</Bucket><Key>app/mp.bin</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Body:       io.NopCloser(strings.NewReader(xmlBody)),
				Request:    req,
			}, nil
		case req.Method == http.MethodPut:
			putStorageHdr = req.Header.Get("X-Oss-Storage-Class")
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

	drv, err := alioss.New(alioss.Config{
		Region:          "cn-hangzhou",
		AccessKeyID:     "AK_OSS",
		SecretAccessKey: "SK_OSS",
		SecurityToken:   "STS_OSS",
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
	if putStorageHdr != "IA" {
		t.Fatalf("Put X-Oss-Storage-Class = %q, want IA", putStorageHdr)
	}
	if _, err = drv.InitMultipart(ctx, "mp.bin", fs.WithStorageClass(fs.StorageColdArchive)); err != nil {
		t.Fatalf("InitMultipart: %v", err)
	}
	if initStorageHdr != "ColdArchive" {
		t.Fatalf("InitMultipart X-Oss-Storage-Class = %q, want ColdArchive", initStorageHdr)
	}

	if err = drv.SetTags(ctx, "a.txt", fs.Tags{"k1": "v1"}); err != nil {
		t.Fatalf("SetTags: %v", err)
	}
	if !strings.Contains(tagPutBody, "<Key>k1</Key>") {
		t.Fatalf("unexpected tag XML: %s", tagPutBody)
	}
	gotTags, err := drv.GetTags(ctx, "a.txt")
	if err != nil || gotTags["k1"] != "v1" {
		t.Fatalf("GetTags = (%+v, %v), want k1=v1", gotTags, err)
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
		fs.WithContentType("image/png"),
		fs.WithMetadata(fs.Metadata{"Author": "oss"}),
	)
	if err != nil {
		t.Fatalf("SignPostPolicy: %v", err)
	}
	if policy.URL != "https://bkt.oss-cn-hangzhou.aliyuncs.com" || policy.Method != "POST" {
		t.Fatalf("unexpected policy URL/Method: %+v", policy)
	}
	if policy.Fields["x-oss-signature-version"] != "OSS4-HMAC-SHA256" || policy.Fields["x-oss-security-token"] != "STS_OSS" || policy.Fields["x-oss-meta-author"] != "oss" {
		t.Fatalf("unexpected OSS V4 fields: %+v", policy.Fields)
	}
	// 验证 OSS V4 签名计算
	dateStr := policy.Fields["x-oss-date"][:8]
	mac := func(k []byte, d string) []byte {
		h := hmac.New(sha256.New, k)
		_, _ = h.Write([]byte(d))
		return h.Sum(nil)
	}
	kSigning := mac(mac(mac(mac([]byte("aliyun_v4SK_OSS"), dateStr), "cn-hangzhou"), "oss"), "aliyun_v4_request")
	wantSig := hex.EncodeToString(mac(kSigning, policy.Fields["policy"]))
	if policy.Fields["x-oss-signature"] != wantSig {
		t.Fatalf("OSS V4 signature = %q, want %q", policy.Fields["x-oss-signature"], wantSig)
	}
	decoded, err := base64.StdEncoding.DecodeString(policy.Fields["policy"])
	if err != nil || !strings.Contains(string(decoded), `"content-length-range"`) {
		t.Fatalf("decoded policy invalid: %q err=%v", string(decoded), err)
	}

	if _, err = drv.SignPostPolicy(ctx, ""); !errors.Is(err, fs.ErrInvalidPath) {
		t.Fatalf("empty path err = %v, want ErrInvalidPath", err)
	}
}
