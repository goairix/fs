package fstest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/goairix/fs/v2"
)

func runCapabilities(t *testing.T, fsys fs.FS, cfg config) {
	ctx := context.Background()
	if err := fsys.Put(ctx, "cap/sample.txt", strings.NewReader("hello capability"),
		fs.WithContentType("text/plain"),
		fs.WithMetadata(fs.Metadata{"Owner": "team-a"}),
	); err != nil {
		t.Fatalf("Put cap/sample.txt: %v", err)
	}

	if resolver, ok := fs.AsURLResolver(fsys); ok {
		t.Run("URLResolver", func(t *testing.T) {
			u, err := resolver.URL(ctx, "cap/sample.txt")
			if err != nil || u == "" {
				t.Fatalf("URL = (%q, %v), want non-empty", u, err)
			}
			parsed, err := resolver.ParsePath(u)
			if err != nil || parsed != "cap/sample.txt" {
				t.Fatalf("ParsePath(%q) = (%q, %v), want cap/sample.txt", u, parsed, err)
			}
			if _, err = resolver.ParsePath("://bad-url"); !errors.Is(err, fs.ErrInvalidArgument) {
				t.Fatalf("ParsePath(invalid) err = %v, want ErrInvalidArgument", err)
			}
		})
	}

	if signer, ok := fs.AsURLSigner(fsys); ok {
		t.Run("URLSigner", func(t *testing.T) {
			getURL, err := signer.SignGetURL(ctx, "cap/sample.txt", fs.WithExpires(5*time.Minute), fs.WithContentDisposition("inline"))
			if err != nil || getURL == "" {
				t.Fatalf("SignGetURL = (%q, %v), want non-empty", getURL, err)
			}
			putURL, err := signer.SignPutURL(ctx, "cap/upload.txt", fs.WithExpires(5*time.Minute), fs.WithContentType("text/plain"))
			if err != nil || putURL == "" {
				t.Fatalf("SignPutURL = (%q, %v), want non-empty", putURL, err)
			}
		})
	}

	if metaUpdater, ok := fs.AsMetadataUpdater(fsys); ok {
		t.Run("MetadataUpdater", func(t *testing.T) {
			meta, err := metaUpdater.GetMetadata(ctx, "cap/sample.txt")
			if err != nil {
				t.Fatalf("GetMetadata: %v", err)
			}
			if meta["owner"] != "team-a" {
				t.Fatalf("GetMetadata = %+v, want owner=team-a", meta)
			}
			// SetMetadata replaces user metadata while preserving Content-Type.
			if err = metaUpdater.SetMetadata(ctx, "cap/sample.txt", fs.Metadata{"Reviewer": "bob"}); err != nil {
				t.Fatalf("SetMetadata: %v", err)
			}
			meta, err = metaUpdater.GetMetadata(ctx, "cap/sample.txt")
			if err != nil {
				t.Fatalf("GetMetadata after SetMetadata: %v", err)
			}
			if meta["reviewer"] != "bob" || meta["owner"] != "" {
				t.Fatalf("metadata after replace = %+v, want only reviewer=bob", meta)
			}
			info, err := fsys.Stat(ctx, "cap/sample.txt")
			if err != nil {
				t.Fatalf("Stat after SetMetadata: %v", err)
			}
			if !strings.HasPrefix(info.ContentType, "text/plain") {
				t.Fatalf("SetMetadata lost ContentType: got %q, want text/plain*", info.ContentType)
			}
			if err = metaUpdater.SetMetadata(ctx, "cap/sample.txt", fs.Metadata{"author": "中文"}); !errors.Is(err, fs.ErrInvalidArgument) {
				t.Fatalf("SetMetadata(non-ASCII) err = %v, want ErrInvalidArgument", err)
			}
		})
	}

	if batch, ok := fs.AsBatchDeleter(fsys); ok {
		t.Run("BatchDeleter", func(t *testing.T) {
			for _, p := range []string{"batch/1.txt", "batch/2.txt"} {
				if err := fsys.Put(ctx, p, strings.NewReader("x")); err != nil {
					t.Fatal(err)
				}
			}
			if err := batch.DeleteBatch(ctx, []string{"batch/1.txt", "batch/2.txt", "batch/missing.txt"}); err != nil {
				t.Fatalf("DeleteBatch: %v", err)
			}
			for _, p := range []string{"batch/1.txt", "batch/2.txt"} {
				if exists, err := fsys.Exists(ctx, p); err != nil || exists {
					t.Fatalf("%s still exists after DeleteBatch: exists=%v err=%v", p, exists, err)
				}
			}
		})
	}

	if tagger, ok := fs.AsTagger(fsys); ok {
		t.Run("Tagger", func(t *testing.T) {
			if err := tagger.SetTags(ctx, "cap/sample.txt", fs.Tags{"env": "test", "team": "core"}); err != nil {
				t.Fatalf("SetTags: %v", err)
			}
			got, err := tagger.GetTags(ctx, "cap/sample.txt")
			if err != nil {
				t.Fatalf("GetTags: %v", err)
			}
			if got["env"] != "test" || got["team"] != "core" || len(got) != 2 {
				t.Fatalf("GetTags = %+v, want env=test team=core", got)
			}
			if err = tagger.SetTags(ctx, "cap/sample.txt", fs.Tags{"env": "prod"}); err != nil {
				t.Fatalf("SetTags replace: %v", err)
			}
			got, err = tagger.GetTags(ctx, "cap/sample.txt")
			if err != nil {
				t.Fatalf("GetTags after replace: %v", err)
			}
			if got["env"] != "prod" || len(got) != 1 {
				t.Fatalf("GetTags after replace = %+v, want only env=prod", got)
			}
			if err = tagger.DeleteTags(ctx, "cap/sample.txt"); err != nil {
				t.Fatalf("DeleteTags: %v", err)
			}
			got, err = tagger.GetTags(ctx, "cap/sample.txt")
			if err != nil {
				t.Fatalf("GetTags after delete: %v", err)
			}
			if len(got) != 0 {
				t.Fatalf("GetTags after delete = %+v, want empty", got)
			}
			if err = tagger.SetTags(ctx, "cap/sample.txt", fs.Tags{"": "bad"}); !errors.Is(err, fs.ErrInvalidArgument) {
				t.Fatalf("SetTags(empty key) err = %v, want ErrInvalidArgument", err)
			}
			if _, err = tagger.GetTags(ctx, "cap/nonexistent.txt"); !errors.Is(err, fs.ErrNotFound) {
				t.Fatalf("GetTags(missing) err = %v, want ErrNotFound", err)
			}
		})
	}

	if postSigner, ok := fs.AsPostPolicySigner(fsys); ok {
		t.Run("PostPolicySigner", func(t *testing.T) {
			policy, err := postSigner.SignPostPolicy(ctx, "cap/post-upload.txt",
				fs.WithExpires(5*time.Minute),
				fs.WithContentLengthRange(1, 1024),
				fs.WithContentType("text/plain"),
				fs.WithMetadata(fs.Metadata{"Author": "tester"}),
			)
			if err != nil {
				t.Fatalf("SignPostPolicy: %v", err)
			}
			if policy == nil || policy.URL == "" || policy.Method != "POST" || len(policy.Fields) == 0 {
				t.Fatalf("unexpected PostPolicy: %+v", policy)
			}
			if !strings.HasSuffix(policy.Fields["key"], "cap/post-upload.txt") {
				t.Fatalf("policy.Fields[key] = %q, want suffix cap/post-upload.txt", policy.Fields["key"])
			}
			if policy.ExpiresAt.IsZero() {
				t.Fatalf("policy.ExpiresAt is zero")
			}

			prefixPolicy, err := postSigner.SignPostPolicy(ctx, "cap/post-img.png",
				fs.WithContentTypePrefix("image/"),
			)
			if err != nil {
				t.Fatalf("SignPostPolicy(prefix): %v", err)
			}
			if prefixPolicy.Fields["Content-Type"] != "" {
				t.Fatalf("Content-Type should not be prefilled for prefix policy, got %q", prefixPolicy.Fields["Content-Type"])
			}

			if _, err = postSigner.SignPostPolicy(ctx, "cap/bad.txt",
				fs.WithContentType("text/plain"),
				fs.WithContentTypePrefix("text/"),
			); !errors.Is(err, fs.ErrInvalidArgument) {
				t.Fatalf("SignPostPolicy(mutually exclusive) err = %v, want ErrInvalidArgument", err)
			}
			if _, err = postSigner.SignPostPolicy(ctx, "cap/bad.txt",
				fs.WithContentLengthRange(100, 10),
			); !errors.Is(err, fs.ErrInvalidArgument) {
				t.Fatalf("SignPostPolicy(invalid range) err = %v, want ErrInvalidArgument", err)
			}
			if _, err = postSigner.SignPostPolicy(ctx, ""); !errors.Is(err, fs.ErrInvalidPath) {
				t.Fatalf("SignPostPolicy(empty path) err = %v, want ErrInvalidPath", err)
			}

			if cfg.livePostPolicyUpload {
				verifyLivePostUpload(t, ctx, fsys, policy, "cap/post-upload.txt", "hello post policy", "", "tester")
				verifyLivePostUpload(t, ctx, fsys, prefixPolicy, "cap/post-img.png", "fake-png-bytes", "image/png", "")
				// 超出 ContentLengthRange 上限（1024）必须被服务端拒绝
				oversizeResp := doPostFormUpload(t, ctx, policy, strings.Repeat("X", 2048), "")
				defer func() { _ = oversizeResp.Body.Close() }()
				if oversizeResp.StatusCode < 400 {
					t.Fatalf("oversize POST upload status = %d, want 4xx rejection", oversizeResp.StatusCode)
				}
			}
		})
	}
}

func doPostFormUpload(t *testing.T, ctx context.Context, policy *fs.PostPolicy, content, extraContentType string) *http.Response {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	// 按字典序先写全部表单字段，最后写 file 字段（对象存储协议要求）
	keys := make([]string, 0, len(policy.Fields))
	for k := range policy.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := mw.WriteField(k, policy.Fields[k]); err != nil {
			t.Fatalf("WriteField %q: %v", k, err)
		}
	}
	if extraContentType != "" {
		if err := mw.WriteField("Content-Type", extraContentType); err != nil {
			t.Fatalf("WriteField Content-Type: %v", err)
		}
	}
	fw, err := mw.CreateFormFile("file", "upload.bin")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err = io.WriteString(fw, content); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	if err = mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req, err := http.NewRequestWithContext(ctx, policy.Method, policy.URL, &body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", policy.URL, err)
	}
	return resp
}

func verifyLivePostUpload(t *testing.T, ctx context.Context, fsys fs.FS, policy *fs.PostPolicy, objPath, content, extraCT, wantAuthor string) {
	t.Helper()
	resp := doPostFormUpload(t, ctx, policy, content, extraCT)
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		t.Fatalf("POST upload %s status=%d body=%s", objPath, resp.StatusCode, string(respBody))
	}

	rc, err := fsys.Get(ctx, objPath)
	if err != nil {
		t.Fatalf("Get after POST %s: %v", objPath, err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(got) != content {
		t.Fatalf("POST uploaded content = (%q, %v), want %q", string(got), err, content)
	}
	if wantAuthor != "" {
		info, serr := fsys.Stat(ctx, objPath)
		if serr != nil {
			t.Fatalf("Stat after POST %s: %v", objPath, serr)
		}
		if info.Metadata["author"] != wantAuthor {
			t.Fatalf("POST uploaded metadata = %+v, want author=%q", info.Metadata, wantAuthor)
		}
	}
}

func runSubPathIsolation(t *testing.T, fsys fs.FS, cfg config) {
	ctx := context.Background()
	if err := fsys.Put(ctx, "reports/q1.txt", strings.NewReader("quarter 1")); err != nil {
		t.Fatalf("Put scoped: %v", err)
	}
	info, err := fsys.Stat(ctx, "reports/q1.txt")
	if err != nil {
		t.Fatalf("Stat scoped: %v", err)
	}
	if info.Path != "reports/q1.txt" {
		t.Fatalf("Stat Path = %q, want reports/q1.txt (SubPath leaked!)", info.Path)
	}

	res, err := fsys.List(ctx, "reports")
	if err != nil {
		t.Fatalf("List scoped: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].Path != "reports/q1.txt" {
		t.Fatalf("List scoped = %+v, want [reports/q1.txt]", res.Items)
	}

	if resolver, ok := fs.AsURLResolver(fsys); ok {
		u, uerr := resolver.URL(ctx, "reports/q1.txt")
		if uerr != nil {
			t.Fatalf("URL scoped: %v", uerr)
		}
		parsed, perr := resolver.ParsePath(u)
		if perr != nil || parsed != "reports/q1.txt" {
			t.Fatalf("ParsePath(%q) = (%q, %v), want reports/q1.txt", u, parsed, perr)
		}
	}

	if uploader, ok := fs.AsMultipartUploader(fsys); ok {
		id, merr := uploader.InitMultipart(ctx, "reports/large.bin")
		if merr != nil {
			t.Fatalf("InitMultipart scoped: %v", merr)
		}
		defer func() { _ = uploader.AbortMultipart(ctx, "reports/large.bin", id) }()
		mpPrefix := "reports/"
		if cfg.exactMultipartPrefix {
			mpPrefix = "reports/large.bin"
		}
		list, lerr := uploader.ListMultiparts(ctx, fs.WithPrefix(mpPrefix))
		if lerr != nil {
			t.Fatalf("ListMultiparts scoped: %v", lerr)
		}
		matched := false
		for _, item := range list {
			if item.UploadID == id {
				if item.Path != "reports/large.bin" {
					t.Fatalf("ListMultiparts leaked SubPath: got %q, want reports/large.bin", item.Path)
				}
				matched = true
			}
		}
		if !matched {
			t.Fatalf("ListMultiparts missing scoped upload %q: %+v", id, list)
		}
	}
}
