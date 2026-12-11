package fs

import (
	"errors"
	iofs "io/fs"
	"testing"
	"time"
)

func TestValidateMetadata(t *testing.T) {
	got, err := ValidateMetadata(Metadata{"Author": "alice", "X-Trace-Id": "123-abc"})
	if err != nil {
		t.Fatal(err)
	}
	if got["author"] != "alice" || got["x-trace-id"] != "123-abc" {
		t.Fatalf("ValidateMetadata = %+v", got)
	}

	if gotNil, err := ValidateMetadata(nil); err != nil || gotNil != nil {
		t.Fatalf("ValidateMetadata(nil) = (%v, %v), want (nil, nil)", gotNil, err)
	}

	invalidCases := []Metadata{
		{"bad_key": "ok"},
		{"": "ok"},
		{"author": "中文"},
		{"author": "line1\nline2"},
		{"author": "\x7f"},
	}
	for _, m := range invalidCases {
		if _, err := ValidateMetadata(m); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("ValidateMetadata(%v) err = %v, want ErrInvalidArgument", m, err)
		}
	}
}

func TestOptionsCompositionAndClamping(t *testing.T) {
	putOpts := ApplyPutOptions(
		WithContentType("text/plain"),
		WithContentType("application/pdf"),
		WithContentDisposition("inline"),
		WithCacheControl("max-age=60"),
		WithMetadata(Metadata{"Author": "alice"}),
		WithContentLength(42),
		WithFileMode(iofs.FileMode(0640)),
	)
	if putOpts.ContentType != "application/pdf" ||
		putOpts.ContentDisposition != "inline" ||
		putOpts.CacheControl != "max-age=60" ||
		putOpts.Metadata["Author"] != "alice" ||
		putOpts.ContentLength != 42 ||
		putOpts.FileMode != 0640 {
		t.Fatalf("unexpected PutOptions: %+v", putOpts)
	}

	mpInit := ApplyMultipartInitOptions(
		WithContentType("application/pdf"),
		WithContentDisposition("inline"),
		WithCacheControl("no-cache"),
		WithMetadata(Metadata{"k": "v"}),
	)
	if mpInit.ContentType != "application/pdf" || mpInit.ContentDisposition != "inline" || mpInit.CacheControl != "no-cache" || mpInit.Metadata["k"] != "v" {
		t.Fatalf("unexpected MultipartInitOptions: %+v", mpInit)
	}

	metaOpts := ApplyMetadataOptions(
		WithContentType("image/png"),
		WithContentDisposition("attachment"),
		WithCacheControl("public"),
	)
	if metaOpts.ContentType != "image/png" || metaOpts.ContentDisposition != "attachment" || metaOpts.CacheControl != "public" {
		t.Fatalf("unexpected MetadataOptions: %+v", metaOpts)
	}

	urlOpts := ApplyURLOptions(
		WithExpires(30*time.Minute),
		WithCDNDomain("https://cdn.example.com/"),
		WithContentType("image/png"),
		WithContentDisposition("inline"),
	)
	if urlOpts.Expires != 30*time.Minute || urlOpts.CDNDomain != "https://cdn.example.com/" || urlOpts.ContentType != "image/png" || urlOpts.ContentDisposition != "inline" {
		t.Fatalf("unexpected URLOptions: %+v", urlOpts)
	}

	// Default and clamped expires
	if defURL := ApplyURLOptions(); defURL.Expires != DefaultSignExpires {
		t.Fatalf("default Expires = %v, want %v", defURL.Expires, DefaultSignExpires)
	}
	if clampedURL := ApplyURLOptions(WithExpires(30 * 24 * time.Hour)); clampedURL.Expires != MaxSignExpires {
		t.Fatalf("clamped Expires = %v, want %v", clampedURL.Expires, MaxSignExpires)
	}

	// List limit default and clamping
	if defList := ApplyListOptions(); defList.Limit != DefaultListLimit {
		t.Fatalf("default Limit = %d, want %d", defList.Limit, DefaultListLimit)
	}
	if clampedList := ApplyListOptions(WithLimit(5000), WithCursor("tok"), WithRecursive(true)); clampedList.Limit != MaxListLimit || clampedList.Cursor != "tok" || !clampedList.Recursive {
		t.Fatalf("unexpected ListOptions: %+v", clampedList)
	}

	// Get range
	getOpts := ApplyGetOptions(WithRange(10, 20))
	if getOpts.Range == nil || getOpts.Range.Offset != 10 || getOpts.Range.Length != 20 {
		t.Fatalf("unexpected GetOptions: %+v", getOpts)
	}

	// Dir concurrency default and override
	if defDir := ApplyDirOptions(); defDir.Concurrency != DefaultConcurrency {
		t.Fatalf("default Concurrency = %d, want %d", defDir.Concurrency, DefaultConcurrency)
	}
	if dirOpts := ApplyDirOptions(WithConcurrency(8)); dirOpts.Concurrency != 8 {
		t.Fatalf("Concurrency = %d, want 8", dirOpts.Concurrency)
	}

	// Upload options
	upOpts := ApplyUploadOptions(
		WithContentType("application/octet-stream"),
		WithContentLength(1024),
		WithPartSize(16<<20),
		WithUploadConcurrency(6),
	)
	if upOpts.ContentType != "application/octet-stream" || upOpts.ContentLength != 1024 || upOpts.PartSize != 16<<20 || upOpts.Concurrency != 6 {
		t.Fatalf("unexpected UploadOptions: %+v", upOpts)
	}
}
