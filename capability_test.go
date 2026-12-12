package fs_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/driver/local"
	"github.com/goairix/fs/v2/memfs"
)

// delegatingFS 仅直接实现 fs.FS，并通过全部 8 个 Provider 接口向底层委托能力探测。
type delegatingFS struct {
	fs.FS
}

var (
	_ fs.MultipartUploaderProvider = (*delegatingFS)(nil)
	_ fs.URLResolverProvider       = (*delegatingFS)(nil)
	_ fs.URLSignerProvider         = (*delegatingFS)(nil)
	_ fs.MetadataUpdaterProvider   = (*delegatingFS)(nil)
	_ fs.BatchDeleterProvider      = (*delegatingFS)(nil)
	_ fs.NativeFileFSProvider      = (*delegatingFS)(nil)
	_ fs.PostPolicySignerProvider  = (*delegatingFS)(nil)
	_ fs.TaggerProvider            = (*delegatingFS)(nil)
)

func (d *delegatingFS) AsMultipartUploader() (fs.MultipartUploader, bool) {
	return fs.AsMultipartUploader(d.FS)
}

func (d *delegatingFS) AsURLResolver() (fs.URLResolver, bool) {
	return fs.AsURLResolver(d.FS)
}

func (d *delegatingFS) AsURLSigner() (fs.URLSigner, bool) {
	return fs.AsURLSigner(d.FS)
}

func (d *delegatingFS) AsMetadataUpdater() (fs.MetadataUpdater, bool) {
	return fs.AsMetadataUpdater(d.FS)
}

func (d *delegatingFS) AsBatchDeleter() (fs.BatchDeleter, bool) {
	return fs.AsBatchDeleter(d.FS)
}

func (d *delegatingFS) AsNativeFileFS() (fs.NativeFileFS, bool) {
	return fs.AsNativeFileFS(d.FS)
}

func (d *delegatingFS) AsPostPolicySigner() (fs.PostPolicySigner, bool) {
	return fs.AsPostPolicySigner(d.FS)
}

func (d *delegatingFS) AsTagger() (fs.Tagger, bool) {
	return fs.AsTagger(d.FS)
}

func TestAsCapabilityDelegation(t *testing.T) {
	base, err := local.New(local.Config{RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = base.Close() }()

	var w fs.FS = &delegatingFS{FS: base}

	if _, ok := fs.AsMultipartUploader(w); !ok {
		t.Fatal("AsMultipartUploader(delegatingFS) = false, want true")
	}
	if _, ok := fs.AsBatchDeleter(w); !ok {
		t.Fatal("AsBatchDeleter(delegatingFS) = false, want true")
	}
	if _, ok := fs.AsNativeFileFS(w); !ok {
		t.Fatal("AsNativeFileFS(delegatingFS) = false, want true")
	}
	if _, ok := fs.AsURLResolver(w); ok {
		t.Fatal("AsURLResolver(delegatingFS) = true, want false")
	}
	if _, ok := fs.AsURLSigner(w); ok {
		t.Fatal("AsURLSigner(delegatingFS) = true, want false")
	}
	if _, ok := fs.AsMetadataUpdater(w); ok {
		t.Fatal("AsMetadataUpdater(delegatingFS) = true, want false")
	}

	// 裸类型断言不应误暴露底层能力，必须走 fs.As*
	if _, ok := w.(fs.MultipartUploader); ok {
		t.Fatal("bare type assertion w.(fs.MultipartUploader) = true, want false")
	}

	// 多层嵌套委托
	var nested fs.FS = &delegatingFS{FS: w}
	if _, ok := fs.AsMultipartUploader(nested); !ok {
		t.Fatal("AsMultipartUploader(nested) = false, want true")
	}
	if _, ok := fs.AsURLSigner(nested); ok {
		t.Fatal("AsURLSigner(nested) = true, want false")
	}

	// nil 安全
	if _, ok := fs.AsMultipartUploader(nil); ok {
		t.Fatal("AsMultipartUploader(nil) = true, want false")
	}
	if _, ok := fs.AsURLResolver(nil); ok {
		t.Fatal("AsURLResolver(nil) = true, want false")
	}
	if _, ok := fs.AsURLSigner(nil); ok {
		t.Fatal("AsURLSigner(nil) = true, want false")
	}
	if _, ok := fs.AsMetadataUpdater(nil); ok {
		t.Fatal("AsMetadataUpdater(nil) = true, want false")
	}
	if _, ok := fs.AsBatchDeleter(nil); ok {
		t.Fatal("AsBatchDeleter(nil) = true, want false")
	}
	if _, ok := fs.AsNativeFileFS(nil); ok {
		t.Fatal("AsNativeFileFS(nil) = true, want false")
	}
	if _, ok := fs.AsPostPolicySigner(nil); ok {
		t.Fatal("AsPostPolicySigner(nil) = true, want false")
	}
	if _, ok := fs.AsTagger(nil); ok {
		t.Fatal("AsTagger(nil) = true, want false")
	}
	if _, ok := fs.AsPostPolicySigner(w); ok {
		t.Fatal("AsPostPolicySigner(local) = true, want false")
	}
	if _, ok := fs.AsTagger(w); ok {
		t.Fatal("AsTagger(local) = true, want false")
	}

	mem := memfs.New()
	var wm fs.FS = &delegatingFS{FS: mem}
	if _, ok := fs.AsPostPolicySigner(wm); !ok {
		t.Fatal("AsPostPolicySigner(delegatingFS(memfs)) = false, want true")
	}
	if _, ok := fs.AsTagger(wm); !ok {
		t.Fatal("AsTagger(delegatingFS(memfs)) = false, want true")
	}
}

func TestValidateTagsAndPostPolicyOptions(t *testing.T) {
	if out, err := fs.ValidateTags(nil); err != nil || out != nil {
		t.Fatalf("ValidateTags(nil) = (%v, %v), want (nil, nil)", out, err)
	}
	if _, err := fs.ValidateTags(fs.Tags{"": "v"}); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("empty key err = %v, want ErrInvalidArgument", err)
	}
	if _, err := fs.ValidateTags(fs.Tags{"k\n": "v"}); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("ctrl key err = %v, want ErrInvalidArgument", err)
	}
	if _, err := fs.ValidateTags(fs.Tags{"k": "v\x00"}); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("ctrl val err = %v, want ErrInvalidArgument", err)
	}
	tooMany := make(fs.Tags)
	for i := 0; i < 11; i++ {
		tooMany[strings.Repeat("k", i+1)] = "v"
	}
	if _, err := fs.ValidateTags(tooMany); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("too many tags err = %v, want ErrInvalidArgument", err)
	}

	o := fs.ApplyPostPolicyOptions(fs.WithExpires(30*24*time.Hour), fs.WithContentLengthRange(1, 1024))
	if o.Expires != fs.MaxSignExpires {
		t.Fatalf("Expires = %v, want clamped %v", o.Expires, fs.MaxSignExpires)
	}
	if _, err := fs.ValidatePostPolicyOptions(o); err != nil {
		t.Fatalf("ValidatePostPolicyOptions valid: %v", err)
	}
	badRange := fs.ApplyPostPolicyOptions(fs.WithContentLengthRange(10, 5))
	if _, err := fs.ValidatePostPolicyOptions(badRange); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("bad range err = %v, want ErrInvalidArgument", err)
	}
	bothCT := fs.ApplyPostPolicyOptions(fs.WithContentType("image/png"), fs.WithContentTypePrefix("image/"))
	if _, err := fs.ValidatePostPolicyOptions(bothCT); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("mutually exclusive CT err = %v, want ErrInvalidArgument", err)
	}
}

func TestStorageClassAndSubCapabilities(t *testing.T) {
	ctx := context.Background()
	src := memfs.New()
	dst := memfs.New()

	if err := fs.Upload(ctx, src, "a/doc.txt", strings.NewReader("hello"), fs.WithStorageClass(fs.StorageInfrequentAccess)); err != nil {
		t.Fatalf("Upload with storage class: %v", err)
	}
	info, err := src.Stat(ctx, "a/doc.txt")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.StorageClass != fs.StorageInfrequentAccess {
		t.Fatalf("StorageClass = %q, want %q", info.StorageClass, fs.StorageInfrequentAccess)
	}

	if err = fs.CopyBetween(ctx, src, "a/doc.txt", dst, "b/doc.txt", fs.WithStorageClass(fs.StorageArchive)); err != nil {
		t.Fatalf("CopyBetween with storage class: %v", err)
	}
	dstInfo, err := dst.Stat(ctx, "b/doc.txt")
	if err != nil {
		t.Fatalf("dst Stat: %v", err)
	}
	if dstInfo.StorageClass != fs.StorageArchive {
		t.Fatalf("dst StorageClass = %q, want %q", dstInfo.StorageClass, fs.StorageArchive)
	}

	sub, err := fs.Sub(dst, "tenant-a")
	if err != nil {
		t.Fatalf("Sub: %v", err)
	}
	if err = sub.Put(ctx, "item.txt", strings.NewReader("data")); err != nil {
		t.Fatalf("sub Put: %v", err)
	}
	tagger, ok := fs.AsTagger(sub)
	if !ok {
		t.Fatal("AsTagger(sub) = false, want true")
	}
	if err = tagger.SetTags(ctx, "item.txt", fs.Tags{"k": "v"}); err != nil {
		t.Fatalf("sub SetTags: %v", err)
	}
	gotTags, err := tagger.GetTags(ctx, "item.txt")
	if err != nil || gotTags["k"] != "v" {
		t.Fatalf("sub GetTags = (%v, %v), want k=v", gotTags, err)
	}
	// 错误路径不得泄漏 tenant-a 前缀
	if _, err = tagger.GetTags(ctx, "missing.txt"); err == nil || strings.Contains(err.Error(), "tenant-a") {
		t.Fatalf("sub GetTags missing err = %v, should not leak tenant-a", err)
	}

	signer, ok := fs.AsPostPolicySigner(sub)
	if !ok {
		t.Fatal("AsPostPolicySigner(sub) = false, want true")
	}
	policy, err := signer.SignPostPolicy(ctx, "up.txt", fs.WithExpires(time.Minute))
	if err != nil {
		t.Fatalf("sub SignPostPolicy: %v", err)
	}
	if policy.Fields["key"] != "tenant-a/up.txt" {
		t.Fatalf("policy key = %q, want tenant-a/up.txt", policy.Fields["key"])
	}
}
