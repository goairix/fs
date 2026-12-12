// Package memfs 提供线程安全的内存文件系统参考实现，
// 实现全部对象存储能力接口，便于单元测试和契约校验。
package memfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goairix/fs/v2"
)

// Option 配置 memfs 实例。
type Option func(*config)

type config struct {
	subPath     string
	baseURL     string
	accessMode  fs.AccessMode
	minPartSize int64
}

// WithSubPath 设置模拟的后端 SubPath 作用域。
func WithSubPath(subPath string) Option {
	return func(c *config) { c.subPath = subPath }
}

// WithBaseURL 设置 URLResolver/URLSigner 的基础域名（默认 https://memfs.local/bucket）。
func WithBaseURL(baseURL string) Option {
	return func(c *config) { c.baseURL = baseURL }
}

// WithAccessMode 设置访问模式（默认 PublicRead）。
func WithAccessMode(mode fs.AccessMode) Option {
	return func(c *config) { c.accessMode = mode }
}

// WithMinPartSize 设置 CompleteMultipart 校验的最小分片字节数（默认 1 字节；传 fs.MinPartSize 可模拟真实云）。
func WithMinPartSize(size int64) Option {
	return func(c *config) { c.minPartSize = size }
}

type storedObject struct {
	data               []byte
	contentType        string
	contentDisposition string
	cacheControl       string
	etag               string
	modTime            time.Time
	mode               iofs.FileMode
	metadata           fs.Metadata
	tags               fs.Tags
	storageClass       fs.StorageClass
}

type storedMultipart struct {
	backendKey         string
	uploadID           string
	contentType        string
	contentDisposition string
	cacheControl       string
	metadata           fs.Metadata
	storageClass       fs.StorageClass
	createTime         time.Time
	parts              map[int]storedPart
}

type storedPart struct {
	data []byte
	etag string
}

type memFS struct {
	mu          sync.RWMutex
	closed      bool
	scope       fs.PathScope
	baseURL     string
	accessMode  fs.AccessMode
	minPartSize int64
	objects     map[string]*storedObject // backendKey -> object (目录占位对象 key 以 "/" 结尾)
	multiparts  map[string]*storedMultipart
	seq         atomic.Uint64
}

var (
	_ fs.FS                = (*memFS)(nil)
	_ fs.MultipartUploader = (*memFS)(nil)
	_ fs.URLResolver       = (*memFS)(nil)
	_ fs.URLSigner         = (*memFS)(nil)
	_ fs.MetadataUpdater   = (*memFS)(nil)
	_ fs.BatchDeleter      = (*memFS)(nil)
	_ fs.PostPolicySigner  = (*memFS)(nil)
	_ fs.Tagger            = (*memFS)(nil)
)

// New 创建内存文件系统实例。
func New(opts ...Option) fs.FS {
	cfg := config{
		baseURL:     "https://memfs.local/bucket",
		accessMode:  fs.PublicRead,
		minPartSize: 1,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	scope, err := fs.NewPathScope(cfg.subPath)
	if err != nil {
		panic(fmt.Sprintf("memfs: invalid subPath %q: %v", cfg.subPath, err))
	}
	if cfg.minPartSize < 1 {
		cfg.minPartSize = 1
	}
	return &memFS{
		scope:       scope,
		baseURL:     strings.TrimRight(cfg.baseURL, "/"),
		accessMode:  cfg.accessMode,
		minPartSize: cfg.minPartSize,
		objects:     make(map[string]*storedObject),
		multiparts:  make(map[string]*storedMultipart),
	}
}

func (m *memFS) checkOpen(op, p string) error {
	if m.closed {
		return fs.WrapPathError(op, p, iofs.ErrClosed)
	}
	return nil
}

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func cloneMetadata(src fs.Metadata) fs.Metadata {
	if len(src) == 0 {
		return nil
	}
	dst := make(fs.Metadata, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneTags(src fs.Tags) fs.Tags {
	if len(src) == 0 {
		return fs.Tags{}
	}
	dst := make(fs.Tags, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (m *memFS) Put(ctx context.Context, p string, r io.Reader, opts ...fs.PutOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	o := fs.ApplyPutOptions(opts...)
	meta, err := fs.ValidateMetadata(o.Metadata)
	if err != nil {
		return fs.WrapPathError("put", p, err)
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("put", p, err)
	}
	logical, _ := m.scope.FromBackend(key)
	if logical == "" {
		return fs.WrapPathError("put", p, fs.ErrInvalidPath)
	}
	if r == nil {
		r = bytes.NewReader(nil)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return fs.WrapPathError("put", p, err)
	}
	mode := o.FileMode
	if mode == 0 {
		mode = 0644
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("put", p); err != nil {
		return err
	}
	m.objects[key] = &storedObject{
		data:               data,
		contentType:        fs.InferContentType(logical, o.ContentType),
		contentDisposition: o.ContentDisposition,
		cacheControl:       o.CacheControl,
		etag:               md5Hex(data),
		modTime:            time.Now().UTC(),
		mode:               mode,
		metadata:           meta,
		storageClass:       o.StorageClass,
	}
	return nil
}

func (m *memFS) Get(ctx context.Context, p string, opts ...fs.GetOption) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o := fs.ApplyGetOptions(opts...)
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return nil, fs.WrapPathError("get", p, err)
	}
	logical, _ := m.scope.FromBackend(key)

	m.mu.RLock()
	defer m.mu.RUnlock()
	if err = m.checkOpen("get", p); err != nil {
		return nil, err
	}
	if logical == "" {
		return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
	}
	obj, ok := m.objects[key]
	if !ok {
		if m.hasDirLocked(key) {
			return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
		}
		return nil, fs.WrapPathError("get", p, fs.ErrNotFound)
	}
	offset, length, rerr := fs.SliceRange(int64(len(obj.data)), o.Range)
	if rerr != nil {
		return nil, fs.WrapPathError("get", p, rerr)
	}
	slice := make([]byte, length)
	copy(slice, obj.data[offset:offset+length])
	return io.NopCloser(bytes.NewReader(slice)), nil
}

func (m *memFS) hasDirLocked(backendKey string) bool {
	if backendKey == "" {
		return true
	}
	prefix := backendKey + "/"
	if _, ok := m.objects[prefix]; ok {
		return true
	}
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func (m *memFS) Stat(ctx context.Context, p string) (*fs.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return nil, fs.WrapPathError("stat", p, err)
	}
	logical, _ := m.scope.FromBackend(key)

	m.mu.RLock()
	defer m.mu.RUnlock()
	if err = m.checkOpen("stat", p); err != nil {
		return nil, err
	}
	if logical == "" {
		return &fs.ObjectInfo{
			Path:  "",
			Name:  ".",
			IsDir: true,
			Mode:  iofs.ModeDir | 0755,
		}, nil
	}
	if obj, ok := m.objects[key]; ok {
		return &fs.ObjectInfo{
			Path:         logical,
			Name:         path.Base(logical),
			Size:         int64(len(obj.data)),
			ModTime:      obj.modTime,
			IsDir:        false,
			ContentType:  obj.contentType,
			ETag:         obj.etag,
			Mode:         obj.mode,
			Metadata:     cloneMetadata(obj.metadata),
			StorageClass: obj.storageClass,
		}, nil
	}
	if m.hasDirLocked(key) {
		var modTime time.Time
		if marker, ok := m.objects[key+"/"]; ok {
			modTime = marker.modTime
		}
		return &fs.ObjectInfo{
			Path:    logical,
			Name:    path.Base(logical),
			Size:    0,
			ModTime: modTime,
			IsDir:   true,
			Mode:    iofs.ModeDir | 0755,
		}, nil
	}
	return nil, fs.WrapPathError("stat", p, fs.ErrNotFound)
}

func (m *memFS) Exists(ctx context.Context, p string) (bool, error) {
	_, err := m.Stat(ctx, p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotFound) {
		return false, nil
	}
	return false, err
}

func (m *memFS) Delete(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("delete", p, err)
	}
	logical, _ := m.scope.FromBackend(key)
	if logical == "" {
		return fs.WrapPathError("delete", p, fs.ErrIsDir)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("delete", p); err != nil {
		return err
	}
	if _, ok := m.objects[key]; ok {
		delete(m.objects, key)
		return nil
	}
	if m.hasDirLocked(key) {
		return fs.WrapPathError("delete", p, fs.ErrIsDir)
	}
	// 删除不存在的对象幂等成功
	return nil
}

func (m *memFS) DeleteBatch(ctx context.Context, paths []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	keys := make([]string, 0, len(paths))
	for _, p := range paths {
		key, err := m.scope.ToBackend(p)
		if err != nil {
			return fs.WrapPathError("delete_batch", p, err)
		}
		logical, _ := m.scope.FromBackend(key)
		if logical == "" {
			return fs.WrapPathError("delete_batch", p, fs.ErrInvalidPath)
		}
		keys = append(keys, key)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkOpen("delete_batch", ""); err != nil {
		return err
	}
	for _, key := range keys {
		delete(m.objects, key)
	}
	return nil
}

func (m *memFS) Copy(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	srcKey, err := m.scope.ToBackend(src)
	if err != nil {
		return fs.WrapPathError("copy", src, err)
	}
	dstKey, err := m.scope.ToBackend(dst)
	if err != nil {
		return fs.WrapPathError("copy", dst, err)
	}
	srcLogical, _ := m.scope.FromBackend(srcKey)
	dstLogical, _ := m.scope.FromBackend(dstKey)
	if srcLogical == "" || dstLogical == "" {
		return fs.WrapPathError("copy", src, fs.ErrInvalidPath)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("copy", src); err != nil {
		return err
	}
	obj, ok := m.objects[srcKey]
	if !ok {
		return fs.WrapPathError("copy", src, fs.ErrNotFound)
	}
	cp := make([]byte, len(obj.data))
	copy(cp, obj.data)
	m.objects[dstKey] = &storedObject{
		data:               cp,
		contentType:        obj.contentType,
		contentDisposition: obj.contentDisposition,
		cacheControl:       obj.cacheControl,
		etag:               obj.etag,
		modTime:            time.Now().UTC(),
		mode:               obj.mode,
		metadata:           cloneMetadata(obj.metadata),
		tags:               cloneTags(obj.tags),
		storageClass:       obj.storageClass,
	}
	return nil
}

func (m *memFS) Move(ctx context.Context, src, dst string) error {
	if err := m.Copy(ctx, src, dst); err != nil {
		return err
	}
	srcClean, _ := fs.CleanPath(src)
	dstClean, _ := fs.CleanPath(dst)
	if srcClean == dstClean {
		return nil
	}
	return m.Delete(ctx, src)
}

func (m *memFS) Mkdir(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	prefix, err := m.scope.ToBackendPrefix(dir)
	if err != nil {
		return fs.WrapPathError("mkdir", dir, err)
	}
	logical, _ := m.scope.FromBackend(prefix)
	if logical == "" {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("mkdir", dir); err != nil {
		return err
	}
	if _, exists := m.objects[prefix]; !exists {
		m.objects[prefix] = &storedObject{
			modTime: time.Now().UTC(),
			mode:    iofs.ModeDir | 0755,
		}
	}
	return nil
}

func (m *memFS) List(ctx context.Context, dir string, opts ...fs.ListOption) (*fs.ListResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o := fs.ApplyListOptions(opts...)
	prefix, err := m.scope.ToBackendPrefix(dir)
	if err != nil {
		return nil, fs.WrapPathError("list", dir, err)
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	if err = m.checkOpen("list", dir); err != nil {
		return nil, err
	}

	seen := make(map[string]fs.ObjectInfo)
	for k, obj := range m.objects {
		if !strings.HasPrefix(k, prefix) || k == prefix {
			continue
		}
		if o.Recursive {
			if strings.HasSuffix(k, "/") {
				continue
			}
			logical, ok := m.scope.FromBackend(k)
			if !ok {
				continue
			}
			seen[logical] = fs.ObjectInfo{
				Path:        logical,
				Name:        path.Base(logical),
				Size:        int64(len(obj.data)),
				ModTime:     obj.modTime,
				IsDir:       false,
				ContentType: obj.contentType,
				ETag:        obj.etag,
				Mode:        obj.mode,
			}
			continue
		}

		rel := strings.TrimPrefix(k, prefix)
		if idx := strings.IndexByte(rel, '/'); idx >= 0 {
			dirKey := prefix + rel[:idx]
			logical, ok := m.scope.FromBackend(dirKey)
			if !ok || logical == "" {
				continue
			}
			if _, exists := seen[logical]; !exists {
				seen[logical] = fs.ObjectInfo{
					Path:  logical,
					Name:  path.Base(logical),
					IsDir: true,
					Mode:  iofs.ModeDir | 0755,
				}
			}
			continue
		}
		logical, ok := m.scope.FromBackend(k)
		if !ok {
			continue
		}
		seen[logical] = fs.ObjectInfo{
			Path:        logical,
			Name:        path.Base(logical),
			Size:        int64(len(obj.data)),
			ModTime:     obj.modTime,
			IsDir:       false,
			ContentType: obj.contentType,
			ETag:        obj.etag,
			Mode:        obj.mode,
		}
	}

	all := make([]fs.ObjectInfo, 0, len(seen))
	for _, info := range seen {
		if o.Cursor != "" && info.Path <= o.Cursor {
			continue
		}
		all = append(all, info)
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].Path < all[j].Path
	})

	hasMore := len(all) > o.Limit
	if hasMore {
		trimmed := make([]fs.ObjectInfo, o.Limit)
		copy(trimmed, all[:o.Limit])
		all = trimmed
	}
	var nextCursor string
	if hasMore && len(all) > 0 {
		nextCursor = all[len(all)-1].Path
	}
	return &fs.ListResult{
		Items:      all,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}, nil
}

func (m *memFS) DeleteDir(ctx context.Context, dir string, opts ...fs.DirOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_ = fs.ApplyDirOptions(opts...)
	prefix, err := m.scope.ToBackendPrefix(dir)
	if err != nil {
		return fs.WrapPathError("delete_dir", dir, err)
	}
	logical, _ := m.scope.FromBackend(prefix)
	if logical == "" {
		return fs.WrapPathError("delete_dir", dir, fs.ErrInvalidPath)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("delete_dir", dir); err != nil {
		return err
	}
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			delete(m.objects, k)
		}
	}
	return nil
}

func (m *memFS) CopyDir(ctx context.Context, src, dst string, opts ...fs.DirOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_ = fs.ApplyDirOptions(opts...)
	srcPrefix, err := m.scope.ToBackendPrefix(src)
	if err != nil {
		return fs.WrapPathError("copy_dir", src, err)
	}
	dstPrefix, err := m.scope.ToBackendPrefix(dst)
	if err != nil {
		return fs.WrapPathError("copy_dir", dst, err)
	}
	srcLogical, _ := m.scope.FromBackend(srcPrefix)
	dstLogical, _ := m.scope.FromBackend(dstPrefix)
	if srcLogical == "" || dstLogical == "" {
		return fs.WrapPathError("copy_dir", src, fs.ErrInvalidPath)
	}
	if dstPrefix == srcPrefix || strings.HasPrefix(dstPrefix, srcPrefix) {
		return fs.WrapPathError("copy_dir", dst, fs.ErrInvalidPath)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("copy_dir", src); err != nil {
		return err
	}
	toCopy := make(map[string]*storedObject)
	for k, obj := range m.objects {
		if strings.HasPrefix(k, srcPrefix) {
			dstKey := dstPrefix + strings.TrimPrefix(k, srcPrefix)
			cp := make([]byte, len(obj.data))
			copy(cp, obj.data)
			toCopy[dstKey] = &storedObject{
				data:               cp,
				contentType:        obj.contentType,
				contentDisposition: obj.contentDisposition,
				cacheControl:       obj.cacheControl,
				etag:               obj.etag,
				modTime:            time.Now().UTC(),
				mode:               obj.mode,
				metadata:           cloneMetadata(obj.metadata),
				tags:               cloneTags(obj.tags),
				storageClass:       obj.storageClass,
			}
		}
	}
	if len(toCopy) == 0 {
		return fs.WrapPathError("copy_dir", src, fs.ErrNotFound)
	}
	for k, v := range toCopy {
		m.objects[k] = v
	}
	return nil
}

func (m *memFS) MoveDir(ctx context.Context, src, dst string, opts ...fs.DirOption) error {
	srcClean, err := fs.CleanPath(src)
	if err != nil || srcClean == "" {
		return fs.WrapPathError("move_dir", src, fs.ErrInvalidPath)
	}
	dstClean, err := fs.CleanPath(dst)
	if err != nil || dstClean == "" {
		return fs.WrapPathError("move_dir", dst, fs.ErrInvalidPath)
	}
	if srcClean == dstClean {
		info, serr := m.Stat(ctx, src)
		if serr != nil {
			return serr
		}
		if !info.IsDir {
			return fs.WrapPathError("move_dir", src, fs.ErrNotDir)
		}
		return nil
	}
	if err := m.CopyDir(ctx, src, dst, opts...); err != nil {
		return err
	}
	return m.DeleteDir(ctx, src, opts...)
}

func (m *memFS) Close() error {
	m.mu.Lock()
	m.closed = true
	m.objects = nil
	m.multiparts = nil
	m.mu.Unlock()
	return nil
}

// --- MultipartUploader ---

func (m *memFS) InitMultipart(ctx context.Context, p string, opts ...fs.MultipartInitOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	o := fs.ApplyMultipartInitOptions(opts...)
	meta, err := fs.ValidateMetadata(o.Metadata)
	if err != nil {
		return "", fs.WrapPathError("init_multipart", p, err)
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return "", fs.WrapPathError("init_multipart", p, err)
	}
	logical, _ := m.scope.FromBackend(key)
	if logical == "" {
		return "", fs.WrapPathError("init_multipart", p, fs.ErrInvalidPath)
	}

	id := fmt.Sprintf("mem-up-%d", m.seq.Add(1))
	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("init_multipart", p); err != nil {
		return "", err
	}
	m.multiparts[id] = &storedMultipart{
		backendKey:         key,
		uploadID:           id,
		contentType:        fs.InferContentType(logical, o.ContentType),
		contentDisposition: o.ContentDisposition,
		cacheControl:       o.CacheControl,
		metadata:           meta,
		storageClass:       o.StorageClass,
		createTime:         time.Now().UTC(),
		parts:              make(map[int]storedPart),
	}
	return id, nil
}

func (m *memFS) UploadPart(ctx context.Context, p, uploadID string, partNumber int, r io.Reader, size int64) (fs.MultipartPart, error) {
	if err := ctx.Err(); err != nil {
		return fs.MultipartPart{}, err
	}
	if partNumber < 1 || partNumber > fs.MaxMultipartParts || size < 0 {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, fs.ErrInvalidArgument)
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, err)
	}
	if r == nil {
		r = bytes.NewReader(nil)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, err)
	}
	if int64(len(data)) != size {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, fmt.Errorf("size mismatch (%d != %d): %w", len(data), size, fs.ErrInvalidArgument))
	}
	etag := md5Hex(data)

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("upload_part", p); err != nil {
		return fs.MultipartPart{}, err
	}
	mp, ok := m.multiparts[uploadID]
	if !ok || mp.backendKey != key {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, fs.ErrNotFound)
	}
	mp.parts[partNumber] = storedPart{data: data, etag: etag}
	return fs.MultipartPart{PartNumber: partNumber, ETag: etag, Size: size}, nil
}

func (m *memFS) CompleteMultipart(ctx context.Context, p, uploadID string, parts []fs.MultipartPart) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("complete_multipart", p, err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("complete_multipart", p); err != nil {
		return err
	}
	mp, ok := m.multiparts[uploadID]
	if !ok || mp.backendKey != key {
		return fs.WrapPathError("complete_multipart", p, fs.ErrNotFound)
	}
	if len(parts) == 0 {
		return fs.WrapPathError("complete_multipart", p, fs.ErrInvalidArgument)
	}
	var totalSize int
	for i, part := range parts {
		stored, exists := mp.parts[part.PartNumber]
		if !exists || stored.etag != part.ETag {
			return fs.WrapPathError("complete_multipart", p, fs.ErrInvalidArgument)
		}
		if i < len(parts)-1 && int64(len(stored.data)) < m.minPartSize {
			return fs.WrapPathError("complete_multipart", p, fmt.Errorf("part %d smaller than minPartSize %d: %w", part.PartNumber, m.minPartSize, fs.ErrInvalidArgument))
		}
		totalSize += len(stored.data)
	}
	data := make([]byte, 0, totalSize)
	for _, part := range parts {
		data = append(data, mp.parts[part.PartNumber].data...)
	}
	m.objects[key] = &storedObject{
		data:               data,
		contentType:        mp.contentType,
		contentDisposition: mp.contentDisposition,
		cacheControl:       mp.cacheControl,
		etag:               md5Hex(data),
		modTime:            time.Now().UTC(),
		mode:               0644,
		metadata:           cloneMetadata(mp.metadata),
		storageClass:       mp.storageClass,
	}
	delete(m.multiparts, uploadID)
	return nil
}

func (m *memFS) AbortMultipart(ctx context.Context, p, uploadID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("abort_multipart", p, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("abort_multipart", p); err != nil {
		return err
	}
	if mp, ok := m.multiparts[uploadID]; ok && mp.backendKey == key {
		delete(m.multiparts, uploadID)
	}
	return nil
}

func (m *memFS) ListMultiparts(ctx context.Context, opts ...fs.MultipartListOption) ([]fs.MultipartUpload, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o := fs.ApplyMultipartListOptions(opts...)
	prefix := ""
	if o.Prefix != "" {
		cleanPrefix, err := fs.CleanPath(o.Prefix)
		if err != nil {
			return nil, fs.WrapPathError("list_multiparts", o.Prefix, err)
		}
		prefix = cleanPrefix
		if strings.HasSuffix(o.Prefix, "/") && prefix != "" {
			prefix += "/"
		}
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := m.checkOpen("list_multiparts", ""); err != nil {
		return nil, err
	}
	out := make([]fs.MultipartUpload, 0)
	for _, mp := range m.multiparts {
		logical, ok := m.scope.FromBackend(mp.backendKey)
		if !ok {
			continue
		}
		if prefix != "" && !strings.HasPrefix(logical, prefix) {
			continue
		}
		out = append(out, fs.MultipartUpload{
			UploadID:   mp.uploadID,
			Path:       logical,
			CreateTime: mp.createTime,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].UploadID < out[j].UploadID
	})
	return out, nil
}

func (m *memFS) ListParts(ctx context.Context, p, uploadID string) ([]fs.MultipartPart, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return nil, fs.WrapPathError("list_parts", p, err)
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err = m.checkOpen("list_parts", p); err != nil {
		return nil, err
	}
	mp, ok := m.multiparts[uploadID]
	if !ok || mp.backendKey != key {
		return nil, fs.WrapPathError("list_parts", p, fs.ErrNotFound)
	}
	parts := make([]fs.MultipartPart, 0, len(mp.parts))
	for num, sp := range mp.parts {
		parts = append(parts, fs.MultipartPart{
			PartNumber: num,
			ETag:       sp.etag,
			Size:       int64(len(sp.data)),
		})
	}
	sort.Slice(parts, func(i, j int) bool {
		return parts[i].PartNumber < parts[j].PartNumber
	})
	return parts, nil
}

// --- URLResolver & URLSigner ---

func (m *memFS) URL(ctx context.Context, p string, opts ...fs.URLOption) (string, error) {
	if m.accessMode == fs.Private {
		return m.SignGetURL(ctx, p, opts...)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	o := fs.ApplyURLOptions(opts...)
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return "", fs.WrapPathError("url", p, err)
	}
	base := m.baseURL
	if o.CDNDomain != "" {
		base = strings.TrimRight(o.CDNDomain, "/")
	}
	return base + "/" + key, nil
}

func (m *memFS) SignGetURL(ctx context.Context, p string, opts ...fs.URLOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	o := fs.ApplyURLOptions(opts...)
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return "", fs.WrapPathError("sign_get_url", p, err)
	}
	base := m.baseURL
	if o.CDNDomain != "" {
		base = strings.TrimRight(o.CDNDomain, "/")
	}
	q := url.Values{}
	q.Set("sig", "mem-get")
	q.Set("expires", fmt.Sprintf("%d", int64(o.Expires.Seconds())))
	if o.ContentDisposition != "" {
		q.Set("response-content-disposition", o.ContentDisposition)
	}
	return base + "/" + key + "?" + q.Encode(), nil
}

func (m *memFS) SignPutURL(ctx context.Context, p string, opts ...fs.URLOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	o := fs.ApplyURLOptions(opts...)
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return "", fs.WrapPathError("sign_put_url", p, err)
	}
	q := url.Values{}
	q.Set("sig", "mem-put")
	q.Set("expires", fmt.Sprintf("%d", int64(o.Expires.Seconds())))
	if o.ContentType != "" {
		q.Set("content-type", o.ContentType)
	}
	return m.baseURL + "/" + key + "?" + q.Encode(), nil
}

func (m *memFS) ParsePath(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid url %q: %w", rawURL, fs.ErrInvalidArgument)
	}
	baseParsed, err := url.Parse(m.baseURL)
	if err != nil {
		return "", err
	}
	basePath := strings.Trim(baseParsed.Path, "/")
	rawPath := strings.TrimPrefix(u.Path, "/")
	if basePath != "" {
		if rawPath == basePath {
			rawPath = ""
		} else if strings.HasPrefix(rawPath, basePath+"/") {
			rawPath = strings.TrimPrefix(rawPath, basePath+"/")
		}
	}
	logical, ok := m.scope.FromBackend(rawPath)
	if !ok {
		return "", fmt.Errorf("url %q outside SubPath scope: %w", rawURL, fs.ErrInvalidArgument)
	}
	return logical, nil
}

// --- MetadataUpdater ---

func (m *memFS) GetMetadata(ctx context.Context, p string) (fs.Metadata, error) {
	info, err := m.Stat(ctx, p)
	if err != nil {
		return nil, err
	}
	if info.IsDir {
		return nil, fs.WrapPathError("get_metadata", p, fs.ErrIsDir)
	}
	if info.Metadata == nil {
		return fs.Metadata{}, nil
	}
	return info.Metadata, nil
}

func (m *memFS) SetMetadata(ctx context.Context, p string, metadata fs.Metadata, opts ...fs.MetadataOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	o := fs.ApplyMetadataOptions(opts...)
	validated, err := fs.ValidateMetadata(metadata)
	if err != nil {
		return fs.WrapPathError("set_metadata", p, err)
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("set_metadata", p, err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("set_metadata", p); err != nil {
		return err
	}
	obj, ok := m.objects[key]
	if !ok {
		if m.hasDirLocked(key) {
			return fs.WrapPathError("set_metadata", p, fs.ErrIsDir)
		}
		return fs.WrapPathError("set_metadata", p, fs.ErrNotFound)
	}
	obj.metadata = validated
	if o.ContentType != "" {
		obj.contentType = o.ContentType
	}
	if o.ContentDisposition != "" {
		obj.contentDisposition = o.ContentDisposition
	}
	if o.CacheControl != "" {
		obj.cacheControl = o.CacheControl
	}
	return nil
}

// --- PostPolicySigner ---

func (m *memFS) SignPostPolicy(ctx context.Context, p string, opts ...fs.PostPolicyOption) (*fs.PostPolicy, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o := fs.ApplyPostPolicyOptions(opts...)
	meta, err := fs.ValidatePostPolicyOptions(o)
	if err != nil {
		return nil, fs.WrapPathError("sign_post_policy", p, err)
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return nil, fs.WrapPathError("sign_post_policy", p, err)
	}
	logical, _ := m.scope.FromBackend(key)
	if logical == "" {
		return nil, fs.WrapPathError("sign_post_policy", p, fs.ErrInvalidPath)
	}

	m.mu.RLock()
	err = m.checkOpen("sign_post_policy", p)
	m.mu.RUnlock()
	if err != nil {
		return nil, err
	}

	base := m.baseURL
	if o.CDNDomain != "" {
		cdn, perr := url.Parse(strings.TrimRight(o.CDNDomain, "/"))
		if perr != nil || cdn.Scheme == "" || cdn.Host == "" {
			return nil, fs.WrapPathError("sign_post_policy", p, fmt.Errorf("invalid CDN domain %q: %w", o.CDNDomain, fs.ErrInvalidArgument))
		}
		base = strings.TrimRight(o.CDNDomain, "/")
	}

	expiresAt := time.Now().UTC().Add(o.Expires)
	fields := map[string]string{
		"key":             key,
		"policy":          "mem-post-policy",
		"x-amz-signature": "mem-post",
	}
	if o.ContentType != "" {
		fields["Content-Type"] = o.ContentType
	}
	for k, v := range meta {
		fields["x-amz-meta-"+k] = v
	}

	return &fs.PostPolicy{
		URL:       base,
		Method:    "POST",
		Fields:    fields,
		ExpiresAt: expiresAt,
	}, nil
}

// --- Tagger ---

func (m *memFS) GetTags(ctx context.Context, p string) (fs.Tags, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return nil, fs.WrapPathError("get_tags", p, err)
	}
	logical, _ := m.scope.FromBackend(key)
	if logical == "" {
		return nil, fs.WrapPathError("get_tags", p, fs.ErrIsDir)
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	if err = m.checkOpen("get_tags", p); err != nil {
		return nil, err
	}
	obj, ok := m.objects[key]
	if !ok {
		if m.hasDirLocked(key) {
			return nil, fs.WrapPathError("get_tags", p, fs.ErrIsDir)
		}
		return nil, fs.WrapPathError("get_tags", p, fs.ErrNotFound)
	}
	return cloneTags(obj.tags), nil
}

func (m *memFS) SetTags(ctx context.Context, p string, tags fs.Tags) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	validated, err := fs.ValidateTags(tags)
	if err != nil {
		return fs.WrapPathError("set_tags", p, err)
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("set_tags", p, err)
	}
	logical, _ := m.scope.FromBackend(key)
	if logical == "" {
		return fs.WrapPathError("set_tags", p, fs.ErrIsDir)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("set_tags", p); err != nil {
		return err
	}
	obj, ok := m.objects[key]
	if !ok {
		if m.hasDirLocked(key) {
			return fs.WrapPathError("set_tags", p, fs.ErrIsDir)
		}
		return fs.WrapPathError("set_tags", p, fs.ErrNotFound)
	}
	obj.tags = validated
	return nil
}

func (m *memFS) DeleteTags(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := m.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("delete_tags", p, err)
	}
	logical, _ := m.scope.FromBackend(key)
	if logical == "" {
		return fs.WrapPathError("delete_tags", p, fs.ErrIsDir)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err = m.checkOpen("delete_tags", p); err != nil {
		return err
	}
	obj, ok := m.objects[key]
	if !ok {
		if m.hasDirLocked(key) {
			return fs.WrapPathError("delete_tags", p, fs.ErrIsDir)
		}
		return fs.WrapPathError("delete_tags", p, fs.ErrNotFound)
	}
	obj.tags = nil
	return nil
}
