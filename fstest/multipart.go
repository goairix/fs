package fstest

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/goairix/fs/v2"
)

func runMultipart(t *testing.T, fsys fs.FS, cfg config) {
	uploader, ok := fs.AsMultipartUploader(fsys)
	if !ok {
		t.Skip("driver does not implement MultipartUploader")
	}
	ctx := context.Background()

	partSize := cfg.minPartSize
	if partSize < 1 {
		partSize = 1
	}

	uploadID, err := uploader.InitMultipart(ctx, "mp/report.bin",
		fs.WithContentType("application/octet-stream"),
		fs.WithContentDisposition("inline"),
		fs.WithMetadata(fs.Metadata{"Author": "alice"}),
	)
	if err != nil {
		t.Fatalf("InitMultipart: %v", err)
	}

	// Upload 3 parts concurrently (parts 1 & 2 = partSize, part 3 = smaller tail)
	partPayloads := [][]byte{
		bytes.Repeat([]byte("A"), int(partSize)),
		bytes.Repeat([]byte("B"), int(partSize)),
		[]byte("TAIL-PART-3"),
	}

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		uploaded []fs.MultipartPart
		errs     = make([]error, len(partPayloads))
	)
	for i, payload := range partPayloads {
		wg.Add(1)
		go func(idx int, data []byte) {
			defer wg.Done()
			part, uerr := uploader.UploadPart(ctx, "mp/report.bin", uploadID, idx+1, bytes.NewReader(data), int64(len(data)))
			if uerr != nil {
				errs[idx] = uerr
				return
			}
			mu.Lock()
			uploaded = append(uploaded, part)
			mu.Unlock()
		}(i, payload)
	}
	wg.Wait()
	for i, uerr := range errs {
		if uerr != nil {
			t.Fatalf("UploadPart %d: %v", i+1, uerr)
		}
	}

	// ListMultiparts with prefix filter
	listPrefix := "mp/"
	abortPrefix := "mp/abort"
	if cfg.exactMultipartPrefix {
		listPrefix = "mp/report.bin"
		abortPrefix = "mp/abort.bin"
	}
	uploads, err := uploader.ListMultiparts(ctx, fs.WithPrefix(listPrefix))
	if err != nil {
		t.Fatalf("ListMultiparts(%s): %v", listPrefix, err)
	}
	found := false
	for _, u := range uploads {
		if u.UploadID == uploadID && u.Path == "mp/report.bin" {
			found = true
		}
	}
	if !found {
		t.Fatalf("ListMultiparts(%s) = %+v, missing uploadID %q with logical path mp/report.bin", listPrefix, uploads, uploadID)
	}
	none, err := uploader.ListMultiparts(ctx, fs.WithPrefix("other/"))
	if err != nil {
		t.Fatalf("ListMultiparts(other/): %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("ListMultiparts(other/) = %+v, want empty", none)
	}

	// ListParts
	listedParts, err := uploader.ListParts(ctx, "mp/report.bin", uploadID)
	if err != nil {
		t.Fatalf("ListParts: %v", err)
	}
	if len(listedParts) != 3 {
		t.Fatalf("ListParts len = %d, want 3", len(listedParts))
	}

	sort.Slice(uploaded, func(i, j int) bool {
		return uploaded[i].PartNumber < uploaded[j].PartNumber
	})
	if err = uploader.CompleteMultipart(ctx, "mp/report.bin", uploadID, uploaded); err != nil {
		t.Fatalf("CompleteMultipart: %v", err)
	}

	rc, err := fsys.Get(ctx, "mp/report.bin")
	if err != nil {
		t.Fatalf("Get completed multipart: %v", err)
	}
	got := readAllClose(t, rc)
	var want bytes.Buffer
	for _, p := range partPayloads {
		want.Write(p)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("completed multipart content mismatch: got %d bytes want %d", len(got), want.Len())
	}

	// AbortMultipart
	abortID, err := uploader.InitMultipart(ctx, "mp/abort.bin")
	if err != nil {
		t.Fatalf("InitMultipart(abort): %v", err)
	}
	if _, err = uploader.UploadPart(ctx, "mp/abort.bin", abortID, 1, strings.NewReader("temp"), 4); err != nil {
		t.Fatalf("UploadPart(abort): %v", err)
	}
	if err = uploader.AbortMultipart(ctx, "mp/abort.bin", abortID); err != nil {
		t.Fatalf("AbortMultipart: %v", err)
	}
	afterAbort, err := uploader.ListMultiparts(ctx, fs.WithPrefix(abortPrefix))
	if err != nil {
		t.Fatalf("ListMultiparts after abort: %v", err)
	}
	for _, u := range afterAbort {
		if u.UploadID == abortID {
			t.Fatalf("aborted upload %q still listed", abortID)
		}
	}

	// Verify helper fs.Upload works end-to-end
	if err = fs.Upload(ctx, fsys, "mp/helper.txt", strings.NewReader(fmt.Sprintf("helper-%d", partSize))); err != nil {
		t.Fatalf("fs.Upload: %v", err)
	}
}
