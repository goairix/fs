package txcos_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // 校验 COS PostObject HMAC-SHA1/SHA1 签名
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goairix/fs/driver/txcos/v2"
	"github.com/goairix/fs/v2"
)

type v22RoundTripFunc func(*http.Request) (*http.Response, error)

func (f v22RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTXCOSPostPolicyAndTagsAndStorageClass(t *testing.T) {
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
			xmlBody := `<Tagging><TagSet><Tag><Key>env</Key><Value>cos</Value></Tag></TagSet></Tagging>`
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
			initStorageHdr = req.Header.Get("X-Cos-Storage-Class")
			xmlBody := `<InitiateMultipartUploadResult><Bucket>bkt-1250000000</Bucket><Key>app/mp.bin</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Body:       io.NopCloser(strings.NewReader(xmlBody)),
				Request:    req,
			}, nil
		case req.Method == http.MethodPut:
			putStorageHdr = req.Header.Get("X-Cos-Storage-Class")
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

	drv, err := txcos.New(txcos.Config{
		BucketURL:    "https://bkt-1250000000.cos.ap-guangzhou.myqcloud.com",
		SecretID:     "AK_COS",
		SecretKey:    "SK_COS",
		SessionToken: "STS_COS",
		SubPath:      "app",
		Transport:    rt,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err = drv.Put(ctx, "a.txt", strings.NewReader("hi"), fs.WithStorageClass(fs.StorageInfrequentAccess)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if putStorageHdr != "STANDARD_IA" {
		t.Fatalf("Put X-Cos-Storage-Class = %q, want STANDARD_IA", putStorageHdr)
	}
	if _, err = drv.InitMultipart(ctx, "mp.bin", fs.WithStorageClass(fs.StorageArchive)); err != nil {
		t.Fatalf("InitMultipart: %v", err)
	}
	if initStorageHdr != "ARCHIVE" {
		t.Fatalf("InitMultipart X-Cos-Storage-Class = %q, want ARCHIVE", initStorageHdr)
	}

	if err = drv.SetTags(ctx, "a.txt", fs.Tags{"env": "cos"}); err != nil {
		t.Fatalf("SetTags: %v", err)
	}
	if !strings.Contains(tagPutBody, "<Key>env</Key>") {
		t.Fatalf("unexpected tag XML: %s", tagPutBody)
	}
	gotTags, err := drv.GetTags(ctx, "a.txt")
	if err != nil || gotTags["env"] != "cos" {
		t.Fatalf("GetTags = (%+v, %v), want env=cos", gotTags, err)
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
		fs.WithMetadata(fs.Metadata{"Author": "cos"}),
	)
	if err != nil {
		t.Fatalf("SignPostPolicy: %v", err)
	}
	if policy.URL != "https://bkt-1250000000.cos.ap-guangzhou.myqcloud.com" || policy.Method != "POST" {
		t.Fatalf("unexpected policy URL/Method: %+v", policy)
	}
	if policy.Fields["q-ak"] != "AK_COS" ||
		policy.Fields["q-sign-algorithm"] != "sha1" ||
		policy.Fields["q-key-time"] == "" ||
		policy.Fields["q-sign-time"] != policy.Fields["q-key-time"] ||
		policy.Fields["x-cos-security-token"] != "STS_COS" ||
		policy.Fields["x-cos-meta-author"] != "cos" {
		t.Fatalf("unexpected COS fields: %+v", policy.Fields)
	}
	rawPolicy, err := base64.StdEncoding.DecodeString(policy.Fields["policy"])
	if err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	skMAC := hmac.New(sha1.New, []byte("SK_COS"))
	_, _ = skMAC.Write([]byte(policy.Fields["q-key-time"]))
	signKey := hex.EncodeToString(skMAC.Sum(nil))
	digest := sha1.Sum(rawPolicy) //nolint:gosec // 校验 COS PostObject 规范
	sigMAC := hmac.New(sha1.New, []byte(signKey))
	_, _ = sigMAC.Write([]byte(hex.EncodeToString(digest[:])))
	wantSig := hex.EncodeToString(sigMAC.Sum(nil))
	if policy.Fields["q-signature"] != wantSig {
		t.Fatalf("COS q-signature = %q, want %q", policy.Fields["q-signature"], wantSig)
	}
	if !strings.Contains(string(rawPolicy), `"bkt-1250000000"`) ||
		!strings.Contains(string(rawPolicy), `"q-key-time"`) ||
		!strings.Contains(string(rawPolicy), `"q-sign-time"`) {
		t.Fatalf("COS policy missing required conditions: %s", string(rawPolicy))
	}

	if _, err = drv.SignPostPolicy(ctx, ""); !errors.Is(err, fs.ErrInvalidPath) {
		t.Fatalf("empty path err = %v, want ErrInvalidPath", err)
	}
}
