package fs_test

import (
	"context"
	"errors"
	iofs "io/fs"
	"strings"
	"testing"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/driver/local"
	"github.com/goairix/fs/v2/fstest"
	"github.com/goairix/fs/v2/memfs"
)

func TestSubConformance(t *testing.T) {
	t.Run("memfs", func(t *testing.T) {
		fstest.Run(
			t,
			func(t *testing.T) fs.FS {
				base := memfs.New()
				t.Cleanup(func() { _ = base.Close() })
				sub, err := fs.Sub(base, "tenant-a")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = sub.Close() })
				return sub
			},
			fstest.WithMinPartSize(1),
			fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
				base := memfs.New()
				t.Cleanup(func() { _ = base.Close() })
				first, err := fs.Sub(base, "tenant-a")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = first.Close() })
				nested, err := fs.Sub(first, subPath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = nested.Close() })
				return nested
			}),
		)
	})

	t.Run("local", func(t *testing.T) {
		fstest.Run(
			t,
			func(t *testing.T) fs.FS {
				base, err := local.New(local.Config{
					RootPath: t.TempDir(),
					BaseURL:  "https://files.example.com/static",
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = base.Close() })
				sub, err := fs.Sub(base, "tenant-a")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = sub.Close() })
				return sub
			},
			fstest.WithMinPartSize(1),
			fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
				base, err := local.New(local.Config{
					RootPath: t.TempDir(),
					BaseURL:  "https://files.example.com/static",
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = base.Close() })
				first, err := fs.Sub(base, "tenant-a")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = first.Close() })
				nested, err := fs.Sub(first, subPath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = nested.Close() })
				return nested
			}),
		)
	})
}

func TestSubCapabilityAccuracy(t *testing.T) {
	noURL, err := local.New(local.Config{RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = noURL.Close() }()

	subLocal, err := fs.Sub(noURL, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subLocal.Close() }()

	if _, ok := fs.AsURLResolver(subLocal); ok {
		t.Fatal("Sub(localNoURL) must not expose URLResolver")
	}
	if _, ok := fs.AsURLSigner(subLocal); ok {
		t.Fatal("Sub(localNoURL) must not expose URLSigner")
	}
	if _, ok := fs.AsNativeFileFS(subLocal); !ok {
		t.Fatal("Sub(localNoURL) must expose NativeFileFS")
	}
	if _, ok := fs.AsMultipartUploader(subLocal); !ok {
		t.Fatal("Sub(localNoURL) must expose MultipartUploader")
	}
	if _, ok := fs.AsBatchDeleter(subLocal); !ok {
		t.Fatal("Sub(localNoURL) must expose BatchDeleter")
	}

	mem := memfs.New()
	defer func() { _ = mem.Close() }()
	subMem, err := fs.Sub(mem, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subMem.Close() }()

	if _, ok := fs.AsURLResolver(subMem); !ok {
		t.Fatal("Sub(memfs) must expose URLResolver")
	}
	if _, ok := fs.AsURLSigner(subMem); !ok {
		t.Fatal("Sub(memfs) must expose URLSigner")
	}
	if _, ok := fs.AsMetadataUpdater(subMem); !ok {
		t.Fatal("Sub(memfs) must expose MetadataUpdater")
	}
	if _, ok := fs.AsNativeFileFS(subMem); ok {
		t.Fatal("Sub(memfs) must not expose NativeFileFS")
	}
}

func TestSubBoundaries(t *testing.T) {
	ctx := context.Background()
	base := memfs.New()
	defer func() { _ = base.Close() }()

	if _, err := fs.Sub(nil, "a"); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("Sub(nil) err = %v, want ErrInvalidArgument", err)
	}
	if _, err := fs.Sub(base, "../x"); !errors.Is(err, fs.ErrInvalidPath) {
		t.Fatalf("Sub(../x) err = %v, want ErrInvalidPath", err)
	}

	subA, err := fs.Sub(base, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subA.Close() }()

	subAB, err := fs.Sub(subA, "b")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subAB.Close() }()

	if derr := subA.DeleteDir(ctx, ""); !errors.Is(derr, fs.ErrInvalidPath) {
		t.Fatalf("DeleteDir(root) err = %v, want ErrInvalidPath", derr)
	}

	// 兄弟作用域 URL 越界校验
	resA, _ := fs.AsURLResolver(subA)
	resAB, _ := fs.AsURLResolver(subAB)
	siblingURL, err := resA.URL(ctx, "other.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, perr := resAB.ParsePath(siblingURL); !errors.Is(perr, fs.ErrInvalidArgument) {
		t.Fatalf("ParsePath(sibling) err = %v, want ErrInvalidArgument", perr)
	}

	// ListMultiparts 边界：tenant-a 绝不能匹配到 tenant-a2
	baseUp, _ := fs.AsMultipartUploader(base)
	id1, err := baseUp.InitMultipart(ctx, "tenant-a/x.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = baseUp.AbortMultipart(ctx, "tenant-a/x.bin", id1) }()
	id2, err := baseUp.InitMultipart(ctx, "tenant-a2/y.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = baseUp.AbortMultipart(ctx, "tenant-a2/y.bin", id2) }()

	tenantA, err := fs.Sub(base, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tenantA.Close() }()
	upA, _ := fs.AsMultipartUploader(tenantA)

	for _, opts := range [][]fs.MultipartListOption{nil, {fs.WithPrefix("")}} {
		list, lerr := upA.ListMultiparts(ctx, opts...)
		if lerr != nil {
			t.Fatalf("ListMultiparts(%v): %v", opts, lerr)
		}
		if len(list) != 1 || list[0].UploadID != id1 || list[0].Path != "x.bin" {
			t.Fatalf("ListMultiparts(%v) = %+v, want only x.bin (%s)", opts, list, id1)
		}
	}
}

func TestSubCloseDoesNotCloseParent(t *testing.T) {
	ctx := context.Background()
	base := memfs.New()
	defer func() { _ = base.Close() }()

	mid, err := fs.Sub(base, "mid")
	if err != nil {
		t.Fatal(err)
	}
	inner, err := fs.Sub(mid, "inner")
	if err != nil {
		t.Fatal(err)
	}

	midUp, _ := fs.AsMultipartUploader(mid)

	// 关闭内层不影响中间层和父层
	if cerr := inner.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	if cerr := inner.Close(); cerr != nil {
		t.Fatalf("second Close must be idempotent: %v", cerr)
	}
	if perr := inner.Put(ctx, "f.txt", strings.NewReader("x")); !errors.Is(perr, iofs.ErrClosed) {
		t.Fatalf("inner.Put after Close err = %v, want ErrClosed", perr)
	}
	if perr := mid.Put(ctx, "ok.txt", strings.NewReader("ok")); perr != nil {
		t.Fatalf("mid.Put after inner Close failed: %v", perr)
	}

	// 关闭中间层后，基于中间层创建的新内层也受影响，但最底层 base 不受影响
	inner2, err := fs.Sub(mid, "inner2")
	if err != nil {
		t.Fatal(err)
	}
	if cerr := mid.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	if perr := mid.Put(ctx, "a.txt", strings.NewReader("x")); !errors.Is(perr, iofs.ErrClosed) {
		t.Fatalf("mid.Put after Close err = %v, want ErrClosed", perr)
	}
	if _, merr := midUp.InitMultipart(ctx, "a.bin"); !errors.Is(merr, iofs.ErrClosed) {
		t.Fatalf("midUp.InitMultipart after Close err = %v, want ErrClosed", merr)
	}
	if _, serr := inner2.Stat(ctx, "any.txt"); !errors.Is(serr, iofs.ErrClosed) {
		t.Fatalf("inner2.Stat after mid Close err = %v, want ErrClosed", serr)
	}
	if _, serr := inner2.Stat(ctx, ""); !errors.Is(serr, iofs.ErrClosed) {
		t.Fatalf("inner2.Stat(root) after mid Close err = %v, want ErrClosed", serr)
	}
	if perr := base.Put(ctx, "parent-alive.txt", strings.NewReader("alive")); perr != nil {
		t.Fatalf("base.Put after mid Close failed: %v", perr)
	}
}

func TestSubErrorDoesNotLeakSubPath(t *testing.T) {
	ctx := context.Background()
	base := memfs.New()
	defer func() { _ = base.Close() }()

	sub, err := fs.Sub(base, "secret-tenant-42")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()

	_, err = sub.Stat(ctx, "missing.txt")
	if !errors.Is(err, fs.ErrNotFound) {
		t.Fatalf("Stat missing err = %v, want ErrNotFound", err)
	}
	if strings.Contains(err.Error(), "secret-tenant-42") {
		t.Fatalf("error leaked internal SubPath: %v", err)
	}
	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Path != "missing.txt" {
		t.Fatalf("PathError.Path = %q, want missing.txt (err=%v)", pe.Path, err)
	}
}
