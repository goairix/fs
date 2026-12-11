package fstest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/goairix/fs/v2"
)

func runCapabilities(t *testing.T, fsys fs.FS) {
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
