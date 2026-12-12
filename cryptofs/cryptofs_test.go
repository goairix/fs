package cryptofs_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	iofs "io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/cryptofs"
	"github.com/goairix/fs/v2/driver/local"
	"github.com/goairix/fs/v2/fstest"
	"github.com/goairix/fs/v2/memfs"
)

func mustKey(t *testing.T, seed byte) []byte {
	t.Helper()
	k := make([]byte, cryptofs.KeySize)
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k
}

func TestCryptoFSConformanceMemFS(t *testing.T) {
	ring, err := cryptofs.NewSingleKey(mustKey(t, 1))
	if err != nil {
		t.Fatal(err)
	}
	fstest.Run(t, func(t *testing.T) fs.FS {
		t.Helper()
		base := memfs.New()
		wrapped, werr := cryptofs.Wrap(base, ring, cryptofs.WithChunkSize(4096))
		if werr != nil {
			t.Fatal(werr)
		}
		return wrapped
	}, fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
		t.Helper()
		base := memfs.New(memfs.WithSubPath(subPath))
		wrapped, werr := cryptofs.Wrap(base, ring, cryptofs.WithChunkSize(4096))
		if werr != nil {
			t.Fatal(werr)
		}
		return wrapped
	}))
}

func TestCryptoFSConformanceLocal(t *testing.T) {
	ring, err := cryptofs.NewSingleKey(mustKey(t, 7))
	if err != nil {
		t.Fatal(err)
	}
	fstest.Run(t, func(t *testing.T) fs.FS {
		t.Helper()
		base, lerr := local.New(local.Config{RootPath: t.TempDir()})
		if lerr != nil {
			t.Fatal(lerr)
		}
		wrapped, werr := cryptofs.Wrap(base, ring)
		if werr != nil {
			t.Fatal(werr)
		}
		return wrapped
	}, fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
		t.Helper()
		base, lerr := local.New(local.Config{
			RootPath: t.TempDir(),
			SubPath:  subPath,
		})
		if lerr != nil {
			t.Fatal(lerr)
		}
		wrapped, werr := cryptofs.Wrap(base, ring)
		if werr != nil {
			t.Fatal(werr)
		}
		return wrapped
	}))
}

func TestCryptoFSCapabilityBoundaries(t *testing.T) {
	ring, err := cryptofs.NewSingleKey(mustKey(t, 2))
	if err != nil {
		t.Fatal(err)
	}
	memWrapped, err := cryptofs.Wrap(memfs.New(), ring)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = memWrapped.Close() }()

	// 安全能力透传
	if _, ok := fs.AsMetadataUpdater(memWrapped); !ok {
		t.Fatal("AsMetadataUpdater = false, want true")
	}
	if _, ok := fs.AsBatchDeleter(memWrapped); !ok {
		t.Fatal("AsBatchDeleter = false, want true")
	}
	if _, ok := fs.AsTagger(memWrapped); !ok {
		t.Fatal("AsTagger = false, want true")
	}

	// 禁止透传会暴露密文或破坏块对齐的能力
	if _, ok := fs.AsURLResolver(memWrapped); ok {
		t.Fatal("AsURLResolver = true, want false")
	}
	if _, ok := fs.AsURLSigner(memWrapped); ok {
		t.Fatal("AsURLSigner = true, want false")
	}
	if _, ok := fs.AsPostPolicySigner(memWrapped); ok {
		t.Fatal("AsPostPolicySigner = true, want false")
	}
	if _, ok := fs.AsMultipartUploader(memWrapped); ok {
		t.Fatal("AsMultipartUploader = true, want false")
	}

	loc, err := local.New(local.Config{RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	locWrapped, err := cryptofs.Wrap(loc, ring)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locWrapped.Close() }()
	if _, ok := fs.AsNativeFileFS(locWrapped); ok {
		t.Fatal("AsNativeFileFS = true, want false")
	}
}

func TestCryptoFSChunkBoundariesAndRanges(t *testing.T) {
	ctx := context.Background()
	const chunkSize = 4096
	ring, err := cryptofs.NewSingleKey(mustKey(t, 3))
	if err != nil {
		t.Fatal(err)
	}
	raw := memfs.New()
	cfs, err := cryptofs.Wrap(raw, ring, cryptofs.WithChunkSize(chunkSize))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cfs.Close() }()

	sizes := []int{0, 1, 17, chunkSize - 1, chunkSize, chunkSize + 1, 3*chunkSize + 777}
	for _, sz := range sizes {
		plain := make([]byte, sz)
		if _, err = io.ReadFull(rand.Reader, plain); err != nil {
			t.Fatal(err)
		}
		name := "cases/file.bin"
		if err = cfs.Put(ctx, name, bytes.NewReader(plain), fs.WithContentLength(int64(sz))); err != nil {
			t.Fatalf("Put(%d): %v", sz, err)
		}

		// 验证底层存储的是加密后密文
		rawInfo, err := raw.Stat(ctx, name)
		if err != nil {
			t.Fatalf("raw Stat(%d): %v", sz, err)
		}
		wantCipherSize := cryptofs.CipherSize(int64(sz), chunkSize)
		if rawInfo.Size != wantCipherSize {
			t.Fatalf("raw cipher size(%d) = %d, want %d", sz, rawInfo.Size, wantCipherSize)
		}
		rawRC, err := raw.Get(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		cipherBytes, _ := io.ReadAll(rawRC)
		_ = rawRC.Close()
		if !bytes.HasPrefix(cipherBytes, []byte("FSCR")) {
			t.Fatalf("ciphertext missing FSCR magic")
		}
		if sz >= 16 && bytes.Contains(cipherBytes, plain) {
			t.Fatalf("ciphertext leaked plaintext for size %d", sz)
		}

		// Stat 与 List 返回明文大小
		info, err := cfs.Stat(ctx, name)
		if err != nil || info.Size != int64(sz) {
			t.Fatalf("Stat(%d) = (%+v, %v), want Size=%d", sz, info, err, sz)
		}
		listRes, err := cfs.List(ctx, "cases")
		if err != nil || len(listRes.Items) != 1 || listRes.Items[0].Size != int64(sz) {
			t.Fatalf("List(%d) = (%+v, %v), want Size=%d", sz, listRes, err, sz)
		}

		// 全量读取校验
		rc, err := cfs.Get(ctx, name)
		if err != nil {
			t.Fatalf("Get(%d): %v", sz, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("Get(%d) mismatch: err=%v len=%d", sz, err, len(got))
		}

		// 跨块 Range 读取校验
		if sz > 2*chunkSize {
			offset := int64(chunkSize - 50)
			length := int64(chunkSize + 200)
			rrc, rerr := cfs.Get(ctx, name, fs.WithRange(offset, length))
			if rerr != nil {
				t.Fatalf("Get range(%d): %v", sz, rerr)
			}
			rgot, rerr := io.ReadAll(rrc)
			_ = rrc.Close()
			if rerr != nil || !bytes.Equal(rgot, plain[offset:offset+length]) {
				t.Fatalf("range(%d) mismatch: err=%v len=%d", sz, rerr, len(rgot))
			}
		}
	}
}

func TestCryptoFSHTTP206Range(t *testing.T) {
	ctx := context.Background()
	ring, err := cryptofs.NewSingleKey(mustKey(t, 9))
	if err != nil {
		t.Fatal(err)
	}
	cfs, err := cryptofs.Wrap(memfs.New(), ring, cryptofs.WithChunkSize(4096))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cfs.Close() }()

	payload := bytes.Repeat([]byte("0123456789abcdef"), 1024) // 16 KiB (4 chunks)
	if err = cfs.Put(ctx, "media/clip.bin", bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.FileServer(http.FS(fs.ToIOFS(ctx, cfs))))
	defer srv.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/media/clip.bin", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=4090-8200")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	want := payload[4090:8201]
	if !bytes.Equal(body, want) {
		t.Fatalf("HTTP 206 body len=%d mismatch want len=%d", len(body), len(want))
	}
}

func TestCryptoFSKeyRotationAndCopyMove(t *testing.T) {
	ctx := context.Background()
	raw := memfs.New()
	k1 := mustKey(t, 10)
	k2 := mustKey(t, 20)

	// 1. 使用 Key 1 写入
	ring1 := cryptofs.KeyRing{PrimaryID: 1, Keys: map[uint32][]byte{1: k1}}
	cfs1, err := cryptofs.Wrap(raw, ring1, cryptofs.WithChunkSize(4096))
	if err != nil {
		t.Fatal(err)
	}
	// 篡改调用方原始切片不应影响已包装的 KeyRing
	k1Copy := append([]byte(nil), k1...)
	for i := range k1 {
		k1[i] = 0
	}
	if err = cfs1.Put(ctx, "v1/secret.txt", strings.NewReader("secret-v1")); err != nil {
		t.Fatal(err)
	}

	// 2. 服务端 Copy/Move 后仍可解密（AAD 不绑定路径）
	if err = cfs1.Copy(ctx, "v1/secret.txt", "v1/copied.txt"); err != nil {
		t.Fatal(err)
	}
	if err = cfs1.Move(ctx, "v1/copied.txt", "v2/moved.txt"); err != nil {
		t.Fatal(err)
	}

	// 3. 轮换到 Key 2（保留 Key 1）
	ring2 := cryptofs.KeyRing{
		PrimaryID: 2,
		Keys: map[uint32][]byte{
			1: k1Copy,
			2: k2,
		},
	}
	cfs2, err := cryptofs.Wrap(raw, ring2, cryptofs.WithChunkSize(4096))
	if err != nil {
		t.Fatal(err)
	}
	if err = cfs2.Put(ctx, "v2/new.txt", strings.NewReader("secret-v2")); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{
		"v1/secret.txt": "secret-v1",
		"v2/moved.txt":  "secret-v1",
		"v2/new.txt":    "secret-v2",
	} {
		rc, gerr := cfs2.Get(ctx, path)
		if gerr != nil {
			t.Fatalf("Get(%s): %v", path, gerr)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != want {
			t.Fatalf("Get(%s) = %q, want %q", path, string(got), want)
		}
	}

	// 4. 下线 Key 1 后读取旧对象应返回 ErrUnknownKeyID
	ringOnly2 := cryptofs.KeyRing{PrimaryID: 2, Keys: map[uint32][]byte{2: k2}}
	cfsOnly2, err := cryptofs.Wrap(raw, ringOnly2, cryptofs.WithChunkSize(4096))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cfsOnly2.Get(ctx, "v1/secret.txt"); !errors.Is(err, cryptofs.ErrUnknownKeyID) {
		t.Fatalf("Get with retired key err = %v, want ErrUnknownKeyID", err)
	}
}

func TestCryptoFSTamperTruncationReorder(t *testing.T) {
	ctx := context.Background()
	const chunkSize = 4096
	raw := memfs.New()
	ring, err := cryptofs.NewSingleKey(mustKey(t, 42))
	if err != nil {
		t.Fatal(err)
	}
	cfs, err := cryptofs.Wrap(raw, ring, cryptofs.WithChunkSize(chunkSize))
	if err != nil {
		t.Fatal(err)
	}

	// 写入 2 块密文对象
	plain := bytes.Repeat([]byte("A"), chunkSize+500)
	if err = cfs.Put(ctx, "doc.bin", bytes.NewReader(plain)); err != nil {
		t.Fatal(err)
	}
	rawRC, err := raw.Get(ctx, "doc.bin")
	if err != nil {
		t.Fatal(err)
	}
	origCipher, _ := io.ReadAll(rawRC)
	_ = rawRC.Close()

	// 1. 篡改密文主体某字节
	tampered := append([]byte(nil), origCipher...)
	tampered[cryptofs.HeaderSize+10] ^= 0xFF
	if err = raw.Put(ctx, "tampered.bin", bytes.NewReader(tampered)); err != nil {
		t.Fatal(err)
	}
	rc, err := cfs.Get(ctx, "tampered.bin")
	if err == nil {
		_, err = io.ReadAll(rc)
		_ = rc.Close()
	}
	if !errors.Is(err, cryptofs.ErrCorruptCiphertext) {
		t.Fatalf("tampered err = %v, want ErrCorruptCiphertext", err)
	}

	// 2. 截断末块（只保留文件头 + 第 0 块，isFinal 不匹配）
	truncated := append([]byte(nil), origCipher[:cryptofs.HeaderSize+chunkSize+cryptofs.TagSize]...)
	if err = raw.Put(ctx, "truncated.bin", bytes.NewReader(truncated)); err != nil {
		t.Fatal(err)
	}
	rc, err = cfs.Get(ctx, "truncated.bin")
	if err == nil {
		_, err = io.ReadAll(rc)
		_ = rc.Close()
	}
	if !errors.Is(err, cryptofs.ErrCorruptCiphertext) {
		t.Fatalf("truncated err = %v, want ErrCorruptCiphertext", err)
	}

	// 3. 交换块 0 与块 1（2 个完整块）
	twoFull := bytes.Repeat([]byte("B"), 2*chunkSize)
	if err = cfs.Put(ctx, "two.bin", bytes.NewReader(twoFull)); err != nil {
		t.Fatal(err)
	}
	rawRC, _ = raw.Get(ctx, "two.bin")
	twoCipher, _ := io.ReadAll(rawRC)
	_ = rawRC.Close()
	encChunk := chunkSize + cryptofs.TagSize
	swapped := make([]byte, len(twoCipher))
	copy(swapped[:cryptofs.HeaderSize], twoCipher[:cryptofs.HeaderSize])
	copy(swapped[cryptofs.HeaderSize:cryptofs.HeaderSize+encChunk], twoCipher[cryptofs.HeaderSize+encChunk:])
	copy(swapped[cryptofs.HeaderSize+encChunk:], twoCipher[cryptofs.HeaderSize:cryptofs.HeaderSize+encChunk])
	if err = raw.Put(ctx, "swapped.bin", bytes.NewReader(swapped)); err != nil {
		t.Fatal(err)
	}
	rc, err = cfs.Get(ctx, "swapped.bin")
	if err == nil {
		_, err = io.ReadAll(rc)
		_ = rc.Close()
	}
	if !errors.Is(err, cryptofs.ErrCorruptCiphertext) {
		t.Fatalf("swapped err = %v, want ErrCorruptCiphertext", err)
	}

	// 4. 未加密短对象（< 32 字节）
	if err = raw.Put(ctx, "short.txt", strings.NewReader("plain text")); err != nil {
		t.Fatal(err)
	}
	if _, err = cfs.Stat(ctx, "short.txt"); !errors.Is(err, cryptofs.ErrCorruptCiphertext) {
		t.Fatalf("Stat short err = %v, want ErrCorruptCiphertext", err)
	}
	if _, err = cfs.Get(ctx, "short.txt"); !errors.Is(err, cryptofs.ErrCorruptCiphertext) {
		t.Fatalf("Get short err = %v, want ErrCorruptCiphertext", err)
	}
}

func TestCryptoFSLargeMultipartPut(t *testing.T) {
	ctx := context.Background()
	ring, err := cryptofs.NewSingleKey(mustKey(t, 99))
	if err != nil {
		t.Fatal(err)
	}
	raw := memfs.New()
	cfs, err := cryptofs.Wrap(raw, ring,
		cryptofs.WithUploadPartSize(fs.MinPartSize),
		cryptofs.WithUploadConcurrency(2),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cfs.Close() }()

	// 6 MiB 超过 5 MiB MinPartSize，触发底层并发分片上传
	payload := make([]byte, 6<<20)
	if _, err = io.ReadFull(rand.Reader, payload); err != nil {
		t.Fatal(err)
	}
	if err = cfs.Put(ctx, "large/blob.bin", bytes.NewReader(payload)); err != nil {
		t.Fatalf("Put 6MiB: %v", err)
	}
	rc, err := cfs.Get(ctx, "large/blob.bin")
	if err != nil {
		t.Fatalf("Get 6MiB: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("6MiB roundtrip mismatch: err=%v len=%d", err, len(got))
	}

	// 验证关闭后再读返回 io/fs.ErrClosed（防止归还池后误用缓冲区）
	rc2, err := cfs.Get(ctx, "large/blob.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err = rc2.Close(); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err = rc2.Read(one[:]); !errors.Is(err, iofs.ErrClosed) {
		t.Fatalf("Read after Close err = %v, want iofs.ErrClosed", err)
	}

	// 验证显式 ContentLength 与实际流长度不符时快速报错
	if err = cfs.Put(ctx, "bad/short.bin", strings.NewReader("abc"), fs.WithContentLength(10)); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("Put short stream err = %v, want ErrInvalidArgument", err)
	}
	if err = cfs.Put(ctx, "bad/long.bin", strings.NewReader("0123456789"), fs.WithContentLength(3)); !errors.Is(err, fs.ErrInvalidArgument) {
		t.Fatalf("Put long stream err = %v, want ErrInvalidArgument", err)
	}
	// 验证负数偏移快速返回 ErrInvalidRange
	if _, err = cfs.Get(ctx, "nonexistent.bin", fs.WithRange(-1, 5)); !errors.Is(err, fs.ErrInvalidRange) {
		t.Fatalf("Get negative offset err = %v, want ErrInvalidRange", err)
	}
}
