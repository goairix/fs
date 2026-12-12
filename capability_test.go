package fs_test

import (
	"testing"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/driver/local"
)

// delegatingFS 仅直接实现 fs.FS，并通过 6 个 Provider 接口向底层委托能力探测。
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
}
