// Package cryptofs 提供纯 Go 标准库实现的透明客户端分块 AES-256-GCM 加密装饰器。
//
// 密文格式（v1）：
//   - 固定 32 字节文件头：Magic("FSCR", 4B) | Version(1, 1B) | Flags(0, 3B) | KeyID(uint32 BE, 4B) | ChunkSize(uint32 BE, 4B) | Salt(16B rand)
//   - 每对象数据密钥 DEK = HKDF-SHA256(masterKey, salt, "github.com/goairix/fs/v2/cryptofs:v1", 32)
//   - 紧随其后为 N 个分块密文：每块包含 ≤ ChunkSize 字节明文 + 16 字节 GCM Tag；
//     12 字节 Nonce = uint64_be(chunkIndex) || isFinal(1B) || 0x000000；
//     AAD = 32 字节完整文件头 || uint64_be(chunkIndex) || isFinal(1B)（不绑定对象路径，保证服务端 Copy/Move 仍可解密）；
//   - 0 字节明文对应恰好 32 字节密文；长度 < 32 字节或块不完整的对象视为损坏密文并返回 ErrCorruptCiphertext。
//
// 能力边界：
//   - 仅通过 fs.XxxProvider 委托透传 MetadataUpdater、BatchDeleter、Tagger；
//   - 严格不透传 URLResolver、URLSigner、PostPolicySigner（会暴露密文）、NativeFileFS、MultipartUploader；
//   - Put 经流式加密后调用底层 fs.Upload，大文件仍自动获得底层并发分片上传能力；
//   - Close() 会转发关闭底层 FS（与 otel.Wrap 一致，持有所有权）。
package cryptofs

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"sync"

	"github.com/goairix/fs/v2"
)

const (
	// HeaderSize 固定密文文件头字节数。
	HeaderSize = 32
	// TagSize AES-256-GCM 认证标签字节数。
	TagSize = 16
	// KeySize AES-256 主密钥长度（32 字节）。
	KeySize = 32

	// DefaultChunkSize 默认加密分块明文大小（64 KiB）。
	DefaultChunkSize = 64 << 10
	// MinChunkSize 允许配置的最小加密分块大小（4 KiB）。
	MinChunkSize = 4 << 10
	// MaxChunkSize 允许配置的最大加密分块大小（1 MiB）。
	MaxChunkSize = 1 << 20

	formatVersion = 1
	hkdfInfo      = "github.com/goairix/fs/v2/cryptofs:v1"
)

var magicBytes = [4]byte{'F', 'S', 'C', 'R'}

var (
	// ErrCorruptCiphertext 表示密文格式非法、被截断、被篡改或未加密。
	ErrCorruptCiphertext = errors.New("cryptofs: corrupt or invalid ciphertext")
	// ErrUnknownKeyID 表示密文头指定的 KeyID 不在当前 KeyRing 中。
	ErrUnknownKeyID = errors.New("cryptofs: unknown key ID")
)

// KeyRing 管理主密钥与多版本密钥轮换。
// 写入始终使用 PrimaryID 对应密钥；读取根据密文头部的 KeyID 自动选择密钥解密。
type KeyRing struct {
	PrimaryID uint32
	Keys      map[uint32][]byte
}

// NewSingleKey 使用单个 32 字节 AES-256 密钥构造 KeyRing（默认 PrimaryID=1）。
func NewSingleKey(key []byte) (KeyRing, error) {
	if len(key) != KeySize {
		return KeyRing{}, fmt.Errorf("cryptofs: key must be %d bytes, got %d: %w", KeySize, len(key), fs.ErrInvalidArgument)
	}
	cp := make([]byte, KeySize)
	copy(cp, key)
	return KeyRing{
		PrimaryID: 1,
		Keys:      map[uint32][]byte{1: cp},
	}, nil
}

func cloneKeyRing(ring KeyRing) (KeyRing, error) {
	if len(ring.Keys) == 0 {
		return KeyRing{}, fmt.Errorf("cryptofs: empty KeyRing: %w", fs.ErrInvalidArgument)
	}
	cloned := make(map[uint32][]byte, len(ring.Keys))
	for id, k := range ring.Keys {
		if len(k) != KeySize {
			return KeyRing{}, fmt.Errorf("cryptofs: key %d must be %d bytes, got %d: %w", id, KeySize, len(k), fs.ErrInvalidArgument)
		}
		cp := make([]byte, KeySize)
		copy(cp, k)
		cloned[id] = cp
	}
	if _, ok := cloned[ring.PrimaryID]; !ok {
		return KeyRing{}, fmt.Errorf("cryptofs: PrimaryID %d not found in Keys: %w", ring.PrimaryID, fs.ErrInvalidArgument)
	}
	return KeyRing{
		PrimaryID: ring.PrimaryID,
		Keys:      cloned,
	}, nil
}

// Option 配置 cryptofs 包装器行为。
type Option func(*config)

type config struct {
	chunkSize         int
	uploadPartSize    int64
	uploadConcurrency int
}

// WithChunkSize 设置新写入对象的分块明文大小（范围 [4 KiB, 1 MiB]，默认 64 KiB）。
// 注意：Stat/List 在不额外拉取文件头的前提下使用此块大小换算明文长度；若历史对象采用不同块大小，
// Get 仍会依据各对象 32 字节文件头中的 ChunkSize 正确解密。
func WithChunkSize(size int) Option {
	return func(c *config) {
		c.chunkSize = size
	}
}

// WithUploadPartSize 设置 Put 内部委托给底层 fs.Upload 的分片大小。
func WithUploadPartSize(size int64) Option {
	return func(c *config) {
		c.uploadPartSize = size
	}
}

// WithUploadConcurrency 设置 Put 内部委托给底层 fs.Upload 的并发分片上传数。
func WithUploadConcurrency(n int) Option {
	return func(c *config) {
		c.uploadConcurrency = n
	}
}

// CipherSize 根据明文长度与分块大小计算对应的精确密文长度。
func CipherSize(plainSize int64, chunkSize int) int64 {
	if plainSize <= 0 {
		return HeaderSize
	}
	cs := int64(chunkSize)
	chunks := (plainSize + cs - 1) / cs
	return HeaderSize + plainSize + chunks*TagSize
}

// PlainSize 根据密文长度与分块大小反算精确明文长度；若密文长度非法返回 ErrCorruptCiphertext。
func PlainSize(cipherSize int64, chunkSize int) (int64, error) {
	if cipherSize < HeaderSize {
		return 0, ErrCorruptCiphertext
	}
	if cipherSize == HeaderSize {
		return 0, nil
	}
	body := cipherSize - HeaderSize
	cs := int64(chunkSize)
	encChunk := cs + TagSize
	fullChunks := body / encChunk
	rem := body % encChunk
	if rem == 0 {
		return fullChunks * cs, nil
	}
	if rem <= TagSize {
		return 0, ErrCorruptCiphertext
	}
	return fullChunks*cs + (rem - TagSize), nil
}

// Wrap 使用透明客户端分块 AES-256-GCM 加密包装底层 fs.FS。
func Wrap(inner fs.FS, ring KeyRing, opts ...Option) (fs.FS, error) {
	if inner == nil {
		return nil, fmt.Errorf("cryptofs: nil inner FS: %w", fs.ErrInvalidArgument)
	}
	clonedRing, err := cloneKeyRing(ring)
	if err != nil {
		return nil, err
	}
	cfg := config{
		chunkSize:         DefaultChunkSize,
		uploadPartSize:    fs.DefaultPartSize,
		uploadConcurrency: fs.DefaultConcurrency,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.chunkSize < MinChunkSize || cfg.chunkSize > MaxChunkSize {
		return nil, fmt.Errorf("cryptofs: chunkSize %d out of range [%d, %d]: %w", cfg.chunkSize, MinChunkSize, MaxChunkSize, fs.ErrInvalidArgument)
	}
	if cfg.uploadConcurrency <= 0 {
		cfg.uploadConcurrency = fs.DefaultConcurrency
	}
	return &cryptoFS{
		inner:             inner,
		ring:              clonedRing,
		chunkSize:         cfg.chunkSize,
		uploadPartSize:    cfg.uploadPartSize,
		uploadConcurrency: cfg.uploadConcurrency,
	}, nil
}

type cryptoFS struct {
	inner             fs.FS
	ring              KeyRing
	chunkSize         int
	uploadPartSize    int64
	uploadConcurrency int
}

var (
	_ fs.FS                      = (*cryptoFS)(nil)
	_ fs.MetadataUpdaterProvider = (*cryptoFS)(nil)
	_ fs.BatchDeleterProvider    = (*cryptoFS)(nil)
	_ fs.TaggerProvider          = (*cryptoFS)(nil)
)

// --- 头部与 AEAD 辅助 ---

type header struct {
	raw       [HeaderSize]byte
	keyID     uint32
	chunkSize int
	salt      [16]byte
}

func newHeader(keyID uint32, chunkSize int) (header, error) {
	var h header
	h.keyID = keyID
	h.chunkSize = chunkSize
	if _, err := io.ReadFull(rand.Reader, h.salt[:]); err != nil {
		return header{}, fmt.Errorf("cryptofs: generate salt: %w", err)
	}
	copy(h.raw[0:4], magicBytes[:])
	h.raw[4] = formatVersion
	h.raw[5], h.raw[6], h.raw[7] = 0, 0, 0
	binary.BigEndian.PutUint32(h.raw[8:12], keyID)
	binary.BigEndian.PutUint32(h.raw[12:16], uint32(chunkSize))
	copy(h.raw[16:32], h.salt[:])
	return h, nil
}

func parseHeader(raw []byte) (header, error) {
	if len(raw) != HeaderSize {
		return header{}, ErrCorruptCiphertext
	}
	if !bytes.Equal(raw[0:4], magicBytes[:]) {
		return header{}, ErrCorruptCiphertext
	}
	if raw[4] != formatVersion {
		return header{}, fmt.Errorf("unsupported version %d: %w", raw[4], ErrCorruptCiphertext)
	}
	if raw[5] != 0 || raw[6] != 0 || raw[7] != 0 {
		return header{}, ErrCorruptCiphertext
	}
	cs := int(binary.BigEndian.Uint32(raw[12:16]))
	if cs < MinChunkSize || cs > MaxChunkSize {
		return header{}, ErrCorruptCiphertext
	}
	var h header
	copy(h.raw[:], raw)
	h.keyID = binary.BigEndian.Uint32(raw[8:12])
	h.chunkSize = cs
	copy(h.salt[:], raw[16:32])
	return h, nil
}

func (c *cryptoFS) newGCMForHeader(h header) (cipher.AEAD, error) {
	masterKey, ok := c.ring.Keys[h.keyID]
	if !ok {
		return nil, fmt.Errorf("keyID %d: %w", h.keyID, ErrUnknownKeyID)
	}
	dek, err := hkdf.Key(sha256.New, masterKey, h.salt[:], hkdfInfo, KeySize)
	if err != nil {
		return nil, fmt.Errorf("cryptofs: hkdf: %w", err)
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, fmt.Errorf("cryptofs: aes: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("cryptofs: gcm: %w", err)
	}
	return aead, nil
}

func fillNonceAndAAD(nonce *[12]byte, aad *[HeaderSize + 9]byte, h *header, chunkIndex uint64, isFinal bool) {
	binary.BigEndian.PutUint64(nonce[0:8], chunkIndex)
	var finalByte byte
	if isFinal {
		finalByte = 1
	}
	nonce[8] = finalByte
	nonce[9], nonce[10], nonce[11] = 0, 0, 0

	copy(aad[0:HeaderSize], h.raw[:])
	binary.BigEndian.PutUint64(aad[HeaderSize:HeaderSize+8], chunkIndex)
	aad[HeaderSize+8] = finalByte
}

// 默认 64 KiB 分块缓冲池（单块最大需要 chunkSize+16+1 字节）。
var defaultBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, DefaultChunkSize+TagSize+1)
		return &b
	},
}

func borrowBuf(minCap int) (*[]byte, []byte) {
	if minCap <= DefaultChunkSize+TagSize+1 {
		bp := defaultBufPool.Get().(*[]byte)
		return bp, (*bp)[:minCap]
	}
	b := make([]byte, minCap)
	return nil, b
}

func releaseBuf(bp *[]byte) {
	if bp != nil {
		defaultBufPool.Put(bp)
	}
}

// --- 流式加密 Reader ---

type encryptingReader struct {
	r          io.Reader
	aead       cipher.AEAD
	hdr        header
	chunkIndex uint64

	plainPtr  *[]byte
	plainBuf  []byte // len = chunkSize + 1（多 1 字节用于探测是否到达 EOF）
	cipherPtr *[]byte
	cipherBuf []byte

	out      []byte
	carry    byte
	hasCarry bool
	done     bool
	err      error
}

func newEncryptingReader(r io.Reader, aead cipher.AEAD, hdr header) *encryptingReader {
	plainPtr, plainBuf := borrowBuf(hdr.chunkSize + 1)
	cipherPtr, cipherBuf := borrowBuf(hdr.chunkSize + TagSize)
	er := &encryptingReader{
		r:         r,
		aead:      aead,
		hdr:       hdr,
		plainPtr:  plainPtr,
		plainBuf:  plainBuf,
		cipherPtr: cipherPtr,
		cipherBuf: cipherBuf,
	}
	er.out = er.hdr.raw[:]
	return er
}

// exactLenReader 在调用方显式指定 WithContentLength 时校验实际读取长度与声明一致。
// 短读/超读返回包装 fs.ErrInvalidArgument 的错误（而非 io.ErrUnexpectedEOF），避免被 io.ReadFull 误判为正常尾块结束。
type exactLenReader struct {
	r        io.Reader
	expected int64
	read     int64
}

func (l *exactLenReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if n > 0 {
		l.read += int64(n)
		if l.read > l.expected {
			return 0, fmt.Errorf("cryptofs: input stream exceeded declared ContentLength %d: %w", l.expected, fs.ErrInvalidArgument)
		}
	}
	if errors.Is(err, io.EOF) && l.read < l.expected {
		return n, fmt.Errorf("cryptofs: input stream truncated (%d < declared ContentLength %d): %w", l.read, l.expected, fs.ErrInvalidArgument)
	}
	return n, err
}

func (e *encryptingReader) release() {
	releaseBuf(e.plainPtr)
	e.plainPtr = nil
	e.plainBuf = nil
	releaseBuf(e.cipherPtr)
	e.cipherPtr = nil
	e.cipherBuf = nil
	e.out = nil
}

func (e *encryptingReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(e.out) > 0 {
		n := copy(p, e.out)
		e.out = e.out[n:]
		return n, nil
	}
	if e.err != nil {
		return 0, e.err
	}
	if e.done {
		e.release()
		return 0, io.EOF
	}

	// 填充 plainBuf：最多读取 chunkSize + 1 字节以判断本块是否为末块
	filled := 0
	if e.hasCarry {
		e.plainBuf[0] = e.carry
		filled = 1
		e.hasCarry = false
	}
	n, rerr := io.ReadFull(e.r, e.plainBuf[filled:])
	filled += n
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		e.err = rerr
		e.release()
		return 0, rerr
	}

	if filled == 0 {
		// 0 字节明文（仅输出了 32 字节文件头）
		e.done = true
		e.release()
		return 0, io.EOF
	}

	var plainChunk []byte
	var isFinal bool
	if filled > e.hdr.chunkSize {
		plainChunk = e.plainBuf[:e.hdr.chunkSize]
		e.carry = e.plainBuf[e.hdr.chunkSize]
		e.hasCarry = true
		isFinal = false
	} else {
		plainChunk = e.plainBuf[:filled]
		isFinal = true
		e.done = true
	}

	var nonce [12]byte
	var aad [HeaderSize + 9]byte
	fillNonceAndAAD(&nonce, &aad, &e.hdr, e.chunkIndex, isFinal)
	e.out = e.aead.Seal(e.cipherBuf[:0], nonce[:], plainChunk, aad[:])
	e.chunkIndex++

	copied := copy(p, e.out)
	e.out = e.out[copied:]
	return copied, nil
}

// --- 流式全量解密 ReadCloser ---

type decryptingReadCloser struct {
	rc         io.ReadCloser
	aead       cipher.AEAD
	hdr        header
	chunkIndex uint64

	encChunkSize int
	cipherPtr    *[]byte
	cipherBuf    []byte // len = chunkSize + TagSize + 1
	plainPtr     *[]byte
	plainBuf     []byte

	out      []byte
	carry    byte
	hasCarry bool
	done     bool
	err      error
	closed   bool
}

func newDecryptingReadCloser(rc io.ReadCloser, aead cipher.AEAD, hdr header) *decryptingReadCloser {
	encChunk := hdr.chunkSize + TagSize
	cipherPtr, cipherBuf := borrowBuf(encChunk + 1)
	plainPtr, plainBuf := borrowBuf(hdr.chunkSize)
	return &decryptingReadCloser{
		rc:           rc,
		aead:         aead,
		hdr:          hdr,
		encChunkSize: encChunk,
		cipherPtr:    cipherPtr,
		cipherBuf:    cipherBuf,
		plainPtr:     plainPtr,
		plainBuf:     plainBuf,
	}
}

func (d *decryptingReadCloser) release() {
	releaseBuf(d.cipherPtr)
	d.cipherPtr = nil
	d.cipherBuf = nil
	releaseBuf(d.plainPtr)
	d.plainPtr = nil
	d.plainBuf = nil
	d.out = nil
}

func (d *decryptingReadCloser) Read(p []byte) (int, error) {
	if d.closed {
		return 0, iofs.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(d.out) > 0 {
		n := copy(p, d.out)
		d.out = d.out[n:]
		return n, nil
	}
	if d.err != nil {
		return 0, d.err
	}
	if d.done {
		return 0, io.EOF
	}

	filled := 0
	if d.hasCarry {
		d.cipherBuf[0] = d.carry
		filled = 1
		d.hasCarry = false
	}
	n, rerr := io.ReadFull(d.rc, d.cipherBuf[filled:])
	filled += n
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		d.err = rerr
		return 0, rerr
	}

	if filled == 0 {
		if d.chunkIndex == 0 {
			// 合法的 0 字节明文对象
			d.done = true
			return 0, io.EOF
		}
		// 不应出现：上个块不是末块却已 EOF
		d.err = ErrCorruptCiphertext
		return 0, d.err
	}

	var chunkCipher []byte
	var isFinal bool
	if filled > d.encChunkSize {
		chunkCipher = d.cipherBuf[:d.encChunkSize]
		d.carry = d.cipherBuf[d.encChunkSize]
		d.hasCarry = true
		isFinal = false
	} else {
		if filled <= TagSize {
			d.err = ErrCorruptCiphertext
			return 0, d.err
		}
		chunkCipher = d.cipherBuf[:filled]
		isFinal = true
		d.done = true
	}

	var nonce [12]byte
	var aad [HeaderSize + 9]byte
	fillNonceAndAAD(&nonce, &aad, &d.hdr, d.chunkIndex, isFinal)
	plain, oerr := d.aead.Open(d.plainBuf[:0], nonce[:], chunkCipher, aad[:])
	if oerr != nil {
		d.err = fmt.Errorf("%w: chunk %d authentication failed", ErrCorruptCiphertext, d.chunkIndex)
		return 0, d.err
	}
	d.chunkIndex++
	d.out = plain

	copied := copy(p, d.out)
	d.out = d.out[copied:]
	return copied, nil
}

func (d *decryptingReadCloser) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
	d.release()
	return d.rc.Close()
}

// --- 范围解密 ReadCloser（支持随机读与 HTTP 206） ---

type rangeDecryptingReadCloser struct {
	rc          io.ReadCloser
	aead        cipher.AEAD
	hdr         header
	chunkIndex  uint64
	endChunk    uint64
	totalChunks uint64
	skipFirst   int
	remaining   int64

	encChunkSize int
	cipherPtr    *[]byte
	cipherBuf    []byte
	plainPtr     *[]byte
	plainBuf     []byte

	out    []byte
	err    error
	closed bool
}

func newRangeDecryptingReadCloser(
	rc io.ReadCloser,
	aead cipher.AEAD,
	hdr header,
	startChunk, endChunk, totalChunks uint64,
	skipFirst int,
	length int64,
) *rangeDecryptingReadCloser {
	encChunk := hdr.chunkSize + TagSize
	cipherPtr, cipherBuf := borrowBuf(encChunk)
	plainPtr, plainBuf := borrowBuf(hdr.chunkSize)
	return &rangeDecryptingReadCloser{
		rc:           rc,
		aead:         aead,
		hdr:          hdr,
		chunkIndex:   startChunk,
		endChunk:     endChunk,
		totalChunks:  totalChunks,
		skipFirst:    skipFirst,
		remaining:    length,
		encChunkSize: encChunk,
		cipherPtr:    cipherPtr,
		cipherBuf:    cipherBuf,
		plainPtr:     plainPtr,
		plainBuf:     plainBuf,
	}
}

func (r *rangeDecryptingReadCloser) release() {
	releaseBuf(r.cipherPtr)
	r.cipherPtr = nil
	r.cipherBuf = nil
	releaseBuf(r.plainPtr)
	r.plainPtr = nil
	r.plainBuf = nil
	r.out = nil
}

func (r *rangeDecryptingReadCloser) Read(p []byte) (int, error) {
	if r.closed {
		return 0, iofs.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.out) > 0 {
		n := copy(p, r.out)
		r.out = r.out[n:]
		return n, nil
	}
	if r.err != nil {
		return 0, r.err
	}
	if r.remaining <= 0 || r.chunkIndex > r.endChunk {
		return 0, io.EOF
	}

	isFinal := r.chunkIndex == r.totalChunks-1
	n, rerr := io.ReadFull(r.rc, r.cipherBuf)
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		r.err = rerr
		return 0, rerr
	}
	if !isFinal && n != r.encChunkSize {
		r.err = ErrCorruptCiphertext
		return 0, r.err
	}
	if n <= TagSize {
		r.err = ErrCorruptCiphertext
		return 0, r.err
	}

	var nonce [12]byte
	var aad [HeaderSize + 9]byte
	fillNonceAndAAD(&nonce, &aad, &r.hdr, r.chunkIndex, isFinal)
	plain, oerr := r.aead.Open(r.plainBuf[:0], nonce[:], r.cipherBuf[:n], aad[:])
	if oerr != nil {
		r.err = fmt.Errorf("%w: chunk %d authentication failed", ErrCorruptCiphertext, r.chunkIndex)
		return 0, r.err
	}
	r.chunkIndex++

	if r.skipFirst > 0 {
		if r.skipFirst > len(plain) {
			r.err = ErrCorruptCiphertext
			return 0, r.err
		}
		plain = plain[r.skipFirst:]
		r.skipFirst = 0
	}
	if int64(len(plain)) > r.remaining {
		plain = plain[:r.remaining]
	}
	r.remaining -= int64(len(plain))
	r.out = plain

	copied := copy(p, r.out)
	r.out = r.out[copied:]
	return copied, nil
}

func (r *rangeDecryptingReadCloser) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.release()
	return r.rc.Close()
}

// --- 核心 fs.FS 实现 ---

func (c *cryptoFS) Put(ctx context.Context, p string, r io.Reader, opts ...fs.PutOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clean, err := fs.CleanPath(p)
	if err != nil || clean == "" {
		return fs.WrapPathError("put", p, fs.ErrInvalidPath)
	}
	if r == nil {
		r = bytes.NewReader(nil)
	}
	o := fs.ApplyPutOptions(opts...)
	if o.ContentLength >= 0 {
		r = &exactLenReader{r: r, expected: o.ContentLength}
	}
	hdr, err := newHeader(c.ring.PrimaryID, c.chunkSize)
	if err != nil {
		return fs.WrapPathError("put", p, err)
	}
	aead, err := c.newGCMForHeader(hdr)
	if err != nil {
		return fs.WrapPathError("put", p, err)
	}

	enc := newEncryptingReader(r, aead, hdr)
	defer enc.release()

	upOpts := []fs.UploadOption{
		fs.WithPartSize(c.uploadPartSize),
		fs.WithUploadConcurrency(c.uploadConcurrency),
	}
	if o.ContentType != "" {
		upOpts = append(upOpts, fs.WithContentType(o.ContentType))
	}
	if o.ContentDisposition != "" {
		upOpts = append(upOpts, fs.WithContentDisposition(o.ContentDisposition))
	}
	if o.CacheControl != "" {
		upOpts = append(upOpts, fs.WithCacheControl(o.CacheControl))
	}
	if o.Metadata != nil {
		upOpts = append(upOpts, fs.WithMetadata(o.Metadata))
	}
	if o.FileMode != 0 {
		upOpts = append(upOpts, fs.WithFileMode(o.FileMode))
	}
	if o.StorageClass != "" {
		upOpts = append(upOpts, fs.WithStorageClass(o.StorageClass))
	}
	if o.ContentLength >= 0 {
		upOpts = append(upOpts, fs.WithContentLength(CipherSize(o.ContentLength, c.chunkSize)))
	}

	return fs.Upload(ctx, c.inner, p, enc, upOpts...)
}

func (c *cryptoFS) Get(ctx context.Context, p string, opts ...fs.GetOption) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o := fs.ApplyGetOptions(opts...)
	if o.Range == nil {
		return c.getFull(ctx, p)
	}
	return c.getRange(ctx, p, o.Range)
}

func (c *cryptoFS) getFull(ctx context.Context, p string) (io.ReadCloser, error) {
	rc, err := c.inner.Get(ctx, p)
	if err != nil {
		return nil, err
	}
	var rawHdr [HeaderSize]byte
	if _, herr := io.ReadFull(rc, rawHdr[:]); herr != nil {
		_ = rc.Close()
		if errors.Is(herr, io.EOF) || errors.Is(herr, io.ErrUnexpectedEOF) {
			return nil, fs.WrapPathError("get", p, ErrCorruptCiphertext)
		}
		return nil, fs.WrapPathError("get", p, herr)
	}
	hdr, err := parseHeader(rawHdr[:])
	if err != nil {
		_ = rc.Close()
		return nil, fs.WrapPathError("get", p, err)
	}
	aead, err := c.newGCMForHeader(hdr)
	if err != nil {
		_ = rc.Close()
		return nil, fs.WrapPathError("get", p, err)
	}
	return newDecryptingReadCloser(rc, aead, hdr), nil
}

func (c *cryptoFS) getRange(ctx context.Context, p string, rng *fs.ByteRange) (io.ReadCloser, error) {
	if rng.Offset < 0 {
		return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
	}
	info, err := c.inner.Stat(ctx, p)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fs.WrapPathError("get", p, fs.ErrNotFound)
	}
	if info.IsDir {
		return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
	}
	if info.Size < HeaderSize {
		return nil, fs.WrapPathError("get", p, ErrCorruptCiphertext)
	}

	hdrRC, err := c.inner.Get(ctx, p, fs.WithRange(0, HeaderSize))
	if err != nil {
		return nil, err
	}
	var rawHdr [HeaderSize]byte
	_, herr := io.ReadFull(hdrRC, rawHdr[:])
	_ = hdrRC.Close()
	if herr != nil {
		if errors.Is(herr, io.EOF) || errors.Is(herr, io.ErrUnexpectedEOF) {
			return nil, fs.WrapPathError("get", p, ErrCorruptCiphertext)
		}
		return nil, fs.WrapPathError("get", p, herr)
	}
	hdr, err := parseHeader(rawHdr[:])
	if err != nil {
		return nil, fs.WrapPathError("get", p, err)
	}
	aead, err := c.newGCMForHeader(hdr)
	if err != nil {
		return nil, fs.WrapPathError("get", p, err)
	}

	plainSize, err := PlainSize(info.Size, hdr.chunkSize)
	if err != nil {
		return nil, fs.WrapPathError("get", p, err)
	}
	offset, length, err := fs.SliceRange(plainSize, rng)
	if err != nil {
		return nil, fs.WrapPathError("get", p, err)
	}
	if length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}

	cs := int64(hdr.chunkSize)
	encChunk := cs + TagSize
	startChunk := uint64(offset / cs)
	endChunk := uint64((offset + length - 1) / cs)
	totalChunks := uint64((plainSize + cs - 1) / cs)

	cipherStart := int64(HeaderSize) + int64(startChunk)*encChunk
	var cipherEnd int64
	if endChunk == totalChunks-1 {
		cipherEnd = info.Size
	} else {
		cipherEnd = int64(HeaderSize) + int64(endChunk+1)*encChunk
	}
	cipherLen := cipherEnd - cipherStart

	rc, err := c.inner.Get(ctx, p, fs.WithRange(cipherStart, cipherLen))
	if err != nil {
		return nil, err
	}
	return newRangeDecryptingReadCloser(
		rc, aead, hdr,
		startChunk, endChunk, totalChunks,
		int(offset%cs), length,
	), nil
}

func (c *cryptoFS) Stat(ctx context.Context, p string) (*fs.ObjectInfo, error) {
	info, err := c.inner.Stat(ctx, p)
	if err != nil {
		return nil, err
	}
	if info == nil || info.IsDir {
		return info, nil
	}
	plainSize, err := PlainSize(info.Size, c.chunkSize)
	if err != nil {
		return nil, fs.WrapPathError("stat", p, err)
	}
	cp := *info
	cp.Size = plainSize
	return &cp, nil
}

func (c *cryptoFS) Exists(ctx context.Context, p string) (bool, error) {
	return c.inner.Exists(ctx, p)
}

func (c *cryptoFS) Delete(ctx context.Context, p string) error {
	return c.inner.Delete(ctx, p)
}

func (c *cryptoFS) Copy(ctx context.Context, src, dst string) error {
	return c.inner.Copy(ctx, src, dst)
}

func (c *cryptoFS) Move(ctx context.Context, src, dst string) error {
	return c.inner.Move(ctx, src, dst)
}

func (c *cryptoFS) List(ctx context.Context, dir string, opts ...fs.ListOption) (*fs.ListResult, error) {
	res, err := c.inner.List(ctx, dir, opts...)
	if err != nil || res == nil {
		return res, err
	}
	items := make([]fs.ObjectInfo, len(res.Items))
	for i, item := range res.Items {
		if !item.IsDir {
			plainSize, perr := PlainSize(item.Size, c.chunkSize)
			if perr != nil {
				return nil, fs.WrapPathError("list", item.Path, perr)
			}
			item.Size = plainSize
		}
		items[i] = item
	}
	return &fs.ListResult{
		Items:      items,
		NextCursor: res.NextCursor,
		HasMore:    res.HasMore,
	}, nil
}

func (c *cryptoFS) Mkdir(ctx context.Context, dir string) error {
	return c.inner.Mkdir(ctx, dir)
}

func (c *cryptoFS) DeleteDir(ctx context.Context, dir string, opts ...fs.DirOption) error {
	return c.inner.DeleteDir(ctx, dir, opts...)
}

func (c *cryptoFS) CopyDir(ctx context.Context, src, dst string, opts ...fs.DirOption) error {
	return c.inner.CopyDir(ctx, src, dst, opts...)
}

func (c *cryptoFS) MoveDir(ctx context.Context, src, dst string, opts ...fs.DirOption) error {
	return c.inner.MoveDir(ctx, src, dst, opts...)
}

func (c *cryptoFS) Close() error {
	return c.inner.Close()
}

// --- 仅透传安全的可选能力（严格不暴露 URL/PostPolicy/NativeFile/Multipart） ---

func (c *cryptoFS) AsMetadataUpdater() (fs.MetadataUpdater, bool) {
	return fs.AsMetadataUpdater(c.inner)
}

func (c *cryptoFS) AsBatchDeleter() (fs.BatchDeleter, bool) {
	return fs.AsBatchDeleter(c.inner)
}

func (c *cryptoFS) AsTagger() (fs.Tagger, bool) {
	return fs.AsTagger(c.inner)
}
