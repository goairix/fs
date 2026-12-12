// Package minio 提供基于 minio-go/v7 的 MinIO 对象存储驱动。
package minio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"math"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/goairix/fs/v2"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const (
	defaultMaxSingleCopySize = 5 << 30  // 5 GiB
	defaultComposePartSize   = 64 << 20 // 64 MiB
	unknownSizePartSize      = 16 << 20 // 16 MiB（避免 minio-go 默认按 5 TiB 分配 ~550 MiB 缓冲）
	maxDeleteBatchSize       = 1000
)

// Config 配置 MinIO 驱动。
type Config struct {
	Endpoint        string        // MinIO 服务地址（host:port 或带协议地址）
	AccessKeyID     string        // AccessKey
	SecretAccessKey string        // SecretKey
	SessionToken    string        // 可选临时 Token
	UseSSL          bool          // 是否启用 HTTPS
	BucketName      string        // 存储桶名称（必填）
	Location        string        // 可选区域（仅在 EnsureBucket 自动建桶时使用）
	SubPath         string        // 可选子路径前缀（对外部透明）
	AccessMode      fs.AccessMode // 访问模式
	EnsureBucket    bool          // 是否在初始化时检查并自动建桶

	// Transport 可选自定义 HTTP 传输；为 nil 时使用 SDK 默认传输。
	Transport http.RoundTripper
}

// Driver 实现 v2 文件系统与对象存储能力接口。
type Driver struct {
	client            *minio.Client
	core              *minio.Core
	config            Config
	scope             fs.PathScope
	maxSingleCopySize int64

	mu     sync.RWMutex
	closed bool
}

var (
	_ fs.FS                = (*Driver)(nil)
	_ fs.MultipartUploader = (*Driver)(nil)
	_ fs.URLResolver       = (*Driver)(nil)
	_ fs.URLSigner         = (*Driver)(nil)
	_ fs.MetadataUpdater   = (*Driver)(nil)
	_ fs.BatchDeleter      = (*Driver)(nil)
	_ fs.PostPolicySigner  = (*Driver)(nil)
	_ fs.Tagger            = (*Driver)(nil)
)

// New 创建 MinIO 驱动实例。
func New(conf Config) (*Driver, error) {
	if strings.TrimSpace(conf.BucketName) == "" {
		return nil, fmt.Errorf("minio: empty BucketName: %w", fs.ErrInvalidArgument)
	}
	scope, err := fs.NewPathScope(conf.SubPath)
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(conf.Endpoint, "/")
	useSSL := conf.UseSSL
	if strings.HasPrefix(endpoint, "https://") {
		endpoint = strings.TrimPrefix(endpoint, "https://")
		useSSL = true
	} else if strings.HasPrefix(endpoint, "http://") {
		endpoint = strings.TrimPrefix(endpoint, "http://")
		useSSL = false
	}
	conf.UseSSL = useSSL
	conf.Endpoint = endpoint

	client, err := minio.New(endpoint, &minio.Options{
		Creds:     credentials.NewStaticV4(conf.AccessKeyID, conf.SecretAccessKey, conf.SessionToken),
		Secure:    useSSL,
		Region:    conf.Location,
		Transport: conf.Transport,
	})
	if err != nil {
		return nil, err
	}

	if conf.EnsureBucket {
		exists, berr := client.BucketExists(context.Background(), conf.BucketName)
		if berr != nil {
			return nil, berr
		}
		if !exists {
			if merr := client.MakeBucket(context.Background(), conf.BucketName, minio.MakeBucketOptions{Region: conf.Location}); merr != nil {
				return nil, merr
			}
		}
	}

	return &Driver{
		client:            client,
		core:              &minio.Core{Client: client},
		config:            conf,
		scope:             scope,
		maxSingleCopySize: defaultMaxSingleCopySize,
	}, nil
}

// Client 返回底层原生 *minio.Client。
func (d *Driver) Client() *minio.Client {
	return d.client
}

func (d *Driver) checkOpen(op, p string) error {
	d.mu.RLock()
	closed := d.closed
	d.mu.RUnlock()
	if closed {
		return fs.WrapPathError(op, p, iofs.ErrClosed)
	}
	return nil
}

func (d *Driver) Close() error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	return nil
}

func escapePathSegments(key string) string {
	segments := strings.Split(key, "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	return strings.Join(segments, "/")
}

func remainingSeekLen(s io.Seeker) (int64, error) {
	cur, err := s.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	end, err := s.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	if _, err = s.Seek(cur, io.SeekStart); err != nil {
		return 0, err
	}
	return end - cur, nil
}

func (d *Driver) Put(ctx context.Context, p string, r io.Reader, opts ...fs.PutOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("put", p); err != nil {
		return err
	}
	o := fs.ApplyPutOptions(opts...)
	meta, err := fs.ValidateMetadata(o.Metadata)
	if err != nil {
		return fs.WrapPathError("put", p, err)
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("put", p, err)
	}
	logical, _ := d.scope.FromBackend(key)
	if logical == "" {
		return fs.WrapPathError("put", p, fs.ErrInvalidPath)
	}

	size := o.ContentLength
	body := r
	if body == nil {
		body = bytes.NewReader(nil)
		size = 0
	} else if size < 0 {
		if rs, ok := body.(io.ReadSeeker); ok {
			if n, serr := remainingSeekLen(rs); serr == nil {
				size = n
			}
		}
	}

	putOpts := minio.PutObjectOptions{
		ContentType:        fs.InferContentType(logical, o.ContentType),
		ContentDisposition: o.ContentDisposition,
		CacheControl:       o.CacheControl,
		UserMetadata:       meta,
		StorageClass:       toMinIOStorageClass(o.StorageClass),
	}
	if size < 0 {
		putOpts.PartSize = unknownSizePartSize
	}
	if size == 0 {
		body = bytes.NewReader(nil)
	}
	_, err = d.client.PutObject(ctx, d.config.BucketName, key, body, size, putOpts)
	return mapError("put", p, err)
}

func (d *Driver) Get(ctx context.Context, p string, opts ...fs.GetOption) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("get", p); err != nil {
		return nil, err
	}
	o := fs.ApplyGetOptions(opts...)
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return nil, fs.WrapPathError("get", p, err)
	}
	logical, _ := d.scope.FromBackend(key)
	if logical == "" {
		return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
	}

	getOpts := minio.GetObjectOptions{}
	if o.Range != nil {
		if o.Range.Offset < 0 {
			return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
		}
		if o.Range.Length == 0 {
			stat, serr := d.client.StatObject(ctx, d.config.BucketName, key, minio.StatObjectOptions{})
			if serr != nil {
				if isStatusOrCode(serr, http.StatusNotFound, "NoSuchKey", "NotFound") {
					if isDir, _ := d.hasDir(ctx, key); isDir {
						return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
					}
				}
				return nil, mapError("get", p, serr)
			}
			if o.Range.Offset > stat.Size {
				return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
			}
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		if o.Range.Length < 0 || o.Range.Offset > math.MaxInt64-o.Range.Length+1 {
			// minio-go SetRange(0, 0) 会发 bytes=0-0（仅 1 字节），仅在 Offset > 0 时设开放末尾 Range
			if o.Range.Offset > 0 {
				if err = getOpts.SetRange(o.Range.Offset, 0); err != nil {
					return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
				}
			}
		} else {
			end := o.Range.Offset + o.Range.Length - 1
			if err = getOpts.SetRange(o.Range.Offset, end); err != nil {
				return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
			}
		}
	}

	// 使用 Core.GetObject 直接发起带 Range 的 HTTP GET，避免 minio.Object.Stat() 删掉 Range 头且无额外 goroutine
	rc, _, _, err := d.core.GetObject(ctx, d.config.BucketName, key, getOpts)
	if err != nil {
		if o.Range != nil && isStatusOrCode(err, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "RequestedRangeNotSatisfiable") {
			if stat, herr := d.client.StatObject(ctx, d.config.BucketName, key, minio.StatObjectOptions{}); herr == nil && o.Range.Offset == stat.Size {
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
			return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
		}
		if isStatusOrCode(err, http.StatusNotFound, "NoSuchKey", "NotFound") {
			if isDir, _ := d.hasDir(ctx, key); isDir {
				return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
			}
		}
		return nil, mapError("get", p, err)
	}
	if rc == nil {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	return rc, nil
}

func (d *Driver) hasDir(ctx context.Context, backendKey string) (bool, error) {
	prefix := strings.TrimRight(backendKey, "/") + "/"
	listCtx, cancel := context.WithCancel(ctx)
	ch := d.client.ListObjects(listCtx, d.config.BucketName, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: false,
		MaxKeys:   1,
	})
	defer func() {
		cancel()
		for range ch {
		}
	}()
	obj, ok := <-ch
	if !ok {
		return false, nil
	}
	if obj.Err != nil {
		return false, obj.Err
	}
	return true, nil
}

func normalizeReturnedMeta(raw map[string]string) fs.Metadata {
	if len(raw) == 0 {
		return nil
	}
	out := make(fs.Metadata, len(raw))
	for k, v := range raw {
		out[strings.ToLower(k)] = v
	}
	return out
}

func (d *Driver) Stat(ctx context.Context, p string) (*fs.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("stat", p); err != nil {
		return nil, err
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return nil, fs.WrapPathError("stat", p, err)
	}
	logical, _ := d.scope.FromBackend(key)
	if logical == "" {
		return &fs.ObjectInfo{
			Path:  "",
			Name:  ".",
			IsDir: true,
			Mode:  iofs.ModeDir | 0755,
		}, nil
	}

	info, err := d.client.StatObject(ctx, d.config.BucketName, key, minio.StatObjectOptions{})
	if err == nil {
		return &fs.ObjectInfo{
			Path:         logical,
			Name:         path.Base(logical),
			Size:         info.Size,
			ModTime:      info.LastModified.UTC().Truncate(time.Second),
			IsDir:        false,
			ContentType:  info.ContentType,
			ETag:         strings.Trim(info.ETag, `"`),
			Mode:         0644,
			Metadata:     normalizeReturnedMeta(info.UserMetadata),
			StorageClass: fromMinIOStorageClass(info.StorageClass),
		}, nil
	}
	if isStatusOrCode(err, http.StatusNotFound, "NoSuchKey", "NotFound") {
		isDir, derr := d.hasDir(ctx, key)
		if derr != nil {
			return nil, mapError("stat", p, derr)
		}
		if isDir {
			return &fs.ObjectInfo{
				Path:  logical,
				Name:  path.Base(logical),
				IsDir: true,
				Mode:  iofs.ModeDir | 0755,
			}, nil
		}
	}
	return nil, mapError("stat", p, err)
}

func (d *Driver) Exists(ctx context.Context, p string) (bool, error) {
	_, err := d.Stat(ctx, p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotFound) {
		return false, nil
	}
	return false, err
}

func (d *Driver) Delete(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("delete", p); err != nil {
		return err
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("delete", p, err)
	}
	logical, _ := d.scope.FromBackend(key)
	if logical == "" {
		return fs.WrapPathError("delete", p, fs.ErrIsDir)
	}

	_, serr := d.client.StatObject(ctx, d.config.BucketName, key, minio.StatObjectOptions{})
	if serr != nil {
		if isStatusOrCode(serr, http.StatusNotFound, "NoSuchKey", "NotFound") {
			if isDir, derr := d.hasDir(ctx, key); derr == nil && isDir {
				return fs.WrapPathError("delete", p, fs.ErrIsDir)
			}
			return nil
		}
		return mapError("delete", p, serr)
	}

	err = d.client.RemoveObject(ctx, d.config.BucketName, key, minio.RemoveObjectOptions{})
	return mapError("delete", p, err)
}

func (d *Driver) removeKeys(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	objectsCh := make(chan minio.ObjectInfo)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(objectsCh)
		for _, k := range keys {
			select {
			case objectsCh <- minio.ObjectInfo{Key: k}:
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	var errs []error
	for rerr := range d.client.RemoveObjects(ctx, d.config.BucketName, objectsCh, minio.RemoveObjectsOptions{}) {
		if rerr.Err != nil {
			errs = append(errs, fmt.Errorf("delete %q: %w", rerr.ObjectName, rerr.Err))
		}
	}
	return errors.Join(errs...)
}

func (d *Driver) DeleteBatch(ctx context.Context, paths []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("delete_batch", ""); err != nil {
		return err
	}
	keys := make([]string, 0, len(paths))
	for _, p := range paths {
		key, err := d.scope.ToBackend(p)
		if err != nil {
			return fs.WrapPathError("delete_batch", p, err)
		}
		logical, _ := d.scope.FromBackend(key)
		if logical == "" {
			return fs.WrapPathError("delete_batch", p, fs.ErrInvalidPath)
		}
		keys = append(keys, key)
	}
	return d.removeKeys(ctx, keys)
}

func (d *Driver) composeCopy(ctx context.Context, srcKey string, totalSize int64, dstOpts minio.CopyDestOptions) error {
	partSize := fs.ComputePartSize(defaultComposePartSize, totalSize)
	var srcs []minio.CopySrcOptions
	for offset := int64(0); offset < totalSize; offset += partSize {
		end := offset + partSize - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		srcs = append(srcs, minio.CopySrcOptions{
			Bucket:     d.config.BucketName,
			Object:     srcKey,
			MatchRange: true,
			Start:      offset,
			End:        end,
		})
	}
	_, err := d.client.ComposeObject(ctx, dstOpts, srcs...)
	return err
}

func (d *Driver) buildComposeDestOpts(dstKey string, stat minio.ObjectInfo) minio.CopyDestOptions {
	userMeta := make(map[string]string, len(stat.UserMetadata)+3)
	for k, v := range stat.UserMetadata {
		userMeta[k] = v
	}
	if stat.ContentType != "" {
		userMeta["Content-Type"] = stat.ContentType
	}
	if cd := stat.Metadata.Get("Content-Disposition"); cd != "" {
		userMeta["Content-Disposition"] = cd
	}
	if cc := stat.Metadata.Get("Cache-Control"); cc != "" {
		userMeta["Cache-Control"] = cc
	}
	return minio.CopyDestOptions{
		Bucket:          d.config.BucketName,
		Object:          dstKey,
		ReplaceMetadata: true,
		UserMetadata:    userMeta,
	}
}

func (d *Driver) Copy(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("copy", src); err != nil {
		return err
	}
	srcKey, err := d.scope.ToBackend(src)
	if err != nil {
		return fs.WrapPathError("copy", src, err)
	}
	dstKey, err := d.scope.ToBackend(dst)
	if err != nil {
		return fs.WrapPathError("copy", dst, err)
	}
	srcLogical, _ := d.scope.FromBackend(srcKey)
	dstLogical, _ := d.scope.FromBackend(dstKey)
	if srcLogical == "" || dstLogical == "" {
		return fs.WrapPathError("copy", src, fs.ErrInvalidPath)
	}

	stat, err := d.client.StatObject(ctx, d.config.BucketName, srcKey, minio.StatObjectOptions{})
	if err != nil {
		return mapError("copy", src, err)
	}
	if srcKey == dstKey {
		return nil
	}
	if stat.Size > d.maxSingleCopySize {
		return mapError("copy", dst, d.composeCopy(ctx, srcKey, stat.Size, d.buildComposeDestOpts(dstKey, stat)))
	}

	_, err = d.client.CopyObject(ctx,
		minio.CopyDestOptions{Bucket: d.config.BucketName, Object: dstKey},
		minio.CopySrcOptions{Bucket: d.config.BucketName, Object: srcKey},
	)
	return mapError("copy", dst, err)
}

func (d *Driver) Move(ctx context.Context, src, dst string) error {
	if err := d.Copy(ctx, src, dst); err != nil {
		return err
	}
	srcClean, _ := fs.CleanPath(src)
	dstClean, _ := fs.CleanPath(dst)
	if srcClean == dstClean {
		return nil
	}
	return d.Delete(ctx, src)
}

func (d *Driver) Mkdir(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("mkdir", dir); err != nil {
		return err
	}
	prefix, err := d.scope.ToBackendPrefix(dir)
	if err != nil {
		return fs.WrapPathError("mkdir", dir, err)
	}
	logical, _ := d.scope.FromBackend(prefix)
	if logical == "" {
		return nil
	}
	_, err = d.client.PutObject(ctx, d.config.BucketName, prefix, bytes.NewReader(nil), 0, minio.PutObjectOptions{})
	return mapError("mkdir", dir, err)
}

func (d *Driver) List(ctx context.Context, dir string, opts ...fs.ListOption) (*fs.ListResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("list", dir); err != nil {
		return nil, err
	}
	o := fs.ApplyListOptions(opts...)
	prefix, err := d.scope.ToBackendPrefix(dir)
	if err != nil {
		return nil, fs.WrapPathError("list", dir, err)
	}

	// 使用可取消的子 context，达到 Limit+1 后立刻取消并排空通道，确保 minio-go 后台 goroutine 必然退出
	listCtx, cancel := context.WithCancel(ctx)
	listOpts := minio.ListObjectsOptions{
		Prefix:     prefix,
		Recursive:  o.Recursive,
		MaxKeys:    o.Limit + 1,
		StartAfter: o.Cursor,
	}
	ch := d.client.ListObjects(listCtx, d.config.BucketName, listOpts)
	defer func() {
		cancel()
		for range ch {
		}
	}()

	items := make([]fs.ObjectInfo, 0, min(o.Limit, 64))
	hasMore := false
	lastKey := ""

	for obj := range ch {
		if obj.Err != nil {
			if listCtx.Err() != nil && hasMore {
				break
			}
			return nil, mapError("list", dir, obj.Err)
		}
		k := obj.Key
		if k == prefix || (o.Cursor != "" && k <= o.Cursor) {
			continue
		}
		isDir := strings.HasSuffix(k, "/")
		if o.Recursive && isDir {
			continue
		}
		logical, ok := d.scope.FromBackend(k)
		if !ok || logical == "" {
			continue
		}
		if len(items) == o.Limit {
			hasMore = true
			cancel()
			break
		}
		lastKey = k
		if isDir {
			items = append(items, fs.ObjectInfo{
				Path:  logical,
				Name:  path.Base(logical),
				IsDir: true,
				Mode:  iofs.ModeDir | 0755,
			})
		} else {
			items = append(items, fs.ObjectInfo{
				Path:    logical,
				Name:    path.Base(logical),
				Size:    obj.Size,
				ModTime: obj.LastModified.UTC().Truncate(time.Second),
				IsDir:   false,
				ETag:    strings.Trim(obj.ETag, `"`),
				Mode:    0644,
			})
		}
	}

	sort.Slice(items, func(i, j int) bool {
		return items[i].Path < items[j].Path
	})
	var nextCursor string
	if hasMore {
		nextCursor = lastKey
	}
	return &fs.ListResult{
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}, nil
}

func (d *Driver) DeleteDir(ctx context.Context, dir string, opts ...fs.DirOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("delete_dir", dir); err != nil {
		return err
	}
	_ = fs.ApplyDirOptions(opts...)
	prefix, err := d.scope.ToBackendPrefix(dir)
	if err != nil {
		return fs.WrapPathError("delete_dir", dir, err)
	}
	logical, _ := d.scope.FromBackend(prefix)
	if logical == "" {
		return fs.WrapPathError("delete_dir", dir, fs.ErrInvalidPath)
	}

	listCtx, cancel := context.WithCancel(ctx)
	ch := d.client.ListObjects(listCtx, d.config.BucketName, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: true,
	})
	defer func() {
		cancel()
		for range ch {
		}
	}()
	// 按批流式删除，避免超大目录将全部 key 缓存在内存中
	batch := make([]string, 0, maxDeleteBatchSize)
	for obj := range ch {
		if obj.Err != nil {
			return mapError("delete_dir", dir, obj.Err)
		}
		batch = append(batch, obj.Key)
		if len(batch) >= maxDeleteBatchSize {
			if derr := d.removeKeys(ctx, batch); derr != nil {
				return derr
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		return d.removeKeys(ctx, batch)
	}
	return nil
}

func (d *Driver) CopyDir(ctx context.Context, src, dst string, opts ...fs.DirOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("copy_dir", src); err != nil {
		return err
	}
	o := fs.ApplyDirOptions(opts...)
	srcPrefix, err := d.scope.ToBackendPrefix(src)
	if err != nil {
		return fs.WrapPathError("copy_dir", src, err)
	}
	dstPrefix, err := d.scope.ToBackendPrefix(dst)
	if err != nil {
		return fs.WrapPathError("copy_dir", dst, err)
	}
	srcLogical, _ := d.scope.FromBackend(srcPrefix)
	dstLogical, _ := d.scope.FromBackend(dstPrefix)
	if srcLogical == "" || dstLogical == "" {
		return fs.WrapPathError("copy_dir", src, fs.ErrInvalidPath)
	}
	if dstPrefix == srcPrefix || strings.HasPrefix(dstPrefix, srcPrefix) {
		return fs.WrapPathError("copy_dir", dst, fs.ErrInvalidPath)
	}

	type copyTask struct {
		srcKey string
		dstKey string
		size   int64
	}
	listCtx, cancel := context.WithCancel(ctx)
	ch := d.client.ListObjects(listCtx, d.config.BucketName, minio.ListObjectsOptions{
		Prefix:    srcPrefix,
		Recursive: true,
	})
	defer func() {
		cancel()
		for range ch {
		}
	}()

	sem := make(chan struct{}, o.Concurrency)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
		found    bool
	)
loop:
	for obj := range ch {
		if obj.Err != nil {
			errMu.Lock()
			if firstErr == nil {
				firstErr = mapError("copy_dir", src, obj.Err)
			}
			errMu.Unlock()
			break
		}
		found = true
		errMu.Lock()
		failed := firstErr != nil
		errMu.Unlock()
		if failed || ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		task := copyTask{
			srcKey: obj.Key,
			dstKey: dstPrefix + strings.TrimPrefix(obj.Key, srcPrefix),
			size:   obj.Size,
		}
		wg.Add(1)
		go func(tk copyTask) {
			defer func() {
				<-sem
				wg.Done()
			}()
			var cerr error
			if tk.size > d.maxSingleCopySize {
				stat, serr := d.client.StatObject(ctx, d.config.BucketName, tk.srcKey, minio.StatObjectOptions{})
				if serr != nil {
					cerr = mapError("copy_dir", src, serr)
				} else {
					cerr = mapError("copy_dir", dst, d.composeCopy(ctx, tk.srcKey, tk.size, d.buildComposeDestOpts(tk.dstKey, stat)))
				}
			} else {
				_, cobjErr := d.client.CopyObject(ctx,
					minio.CopyDestOptions{Bucket: d.config.BucketName, Object: tk.dstKey},
					minio.CopySrcOptions{Bucket: d.config.BucketName, Object: tk.srcKey},
				)
				cerr = mapError("copy_dir", dst, cobjErr)
			}
			if cerr != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = cerr
				}
				errMu.Unlock()
			}
		}(task)
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if !found {
		return fs.WrapPathError("copy_dir", src, fs.ErrNotFound)
	}
	return nil
}

func (d *Driver) MoveDir(ctx context.Context, src, dst string, opts ...fs.DirOption) error {
	srcClean, err := fs.CleanPath(src)
	if err != nil || srcClean == "" {
		return fs.WrapPathError("move_dir", src, fs.ErrInvalidPath)
	}
	dstClean, err := fs.CleanPath(dst)
	if err != nil || dstClean == "" {
		return fs.WrapPathError("move_dir", dst, fs.ErrInvalidPath)
	}
	if srcClean == dstClean {
		info, serr := d.Stat(ctx, src)
		if serr != nil {
			return serr
		}
		if info == nil || !info.IsDir {
			return fs.WrapPathError("move_dir", src, fs.ErrNotDir)
		}
		return nil
	}
	if err := d.CopyDir(ctx, src, dst, opts...); err != nil {
		return err
	}
	return d.DeleteDir(ctx, src, opts...)
}

// --- MetadataUpdater ---

func (d *Driver) GetMetadata(ctx context.Context, p string) (fs.Metadata, error) {
	info, err := d.Stat(ctx, p)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fs.WrapPathError("get_metadata", p, fs.ErrNotFound)
	}
	if info.IsDir {
		return nil, fs.WrapPathError("get_metadata", p, fs.ErrIsDir)
	}
	if info.Metadata == nil {
		return fs.Metadata{}, nil
	}
	return info.Metadata, nil
}

func (d *Driver) SetMetadata(ctx context.Context, p string, metadata fs.Metadata, opts ...fs.MetadataOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("set_metadata", p); err != nil {
		return err
	}
	validated, err := fs.ValidateMetadata(metadata)
	if err != nil {
		return fs.WrapPathError("set_metadata", p, err)
	}
	o := fs.ApplyMetadataOptions(opts...)
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("set_metadata", p, err)
	}

	stat, err := d.client.StatObject(ctx, d.config.BucketName, key, minio.StatObjectOptions{})
	if err != nil {
		return mapError("set_metadata", p, err)
	}

	userMeta := make(map[string]string, len(validated)+3)
	for k, v := range validated {
		userMeta[k] = v
	}
	ct := stat.ContentType
	if o.ContentType != "" {
		ct = o.ContentType
	}
	if ct != "" {
		userMeta["Content-Type"] = ct
	}
	cd := stat.Metadata.Get("Content-Disposition")
	if o.ContentDisposition != "" {
		cd = o.ContentDisposition
	}
	if cd != "" {
		userMeta["Content-Disposition"] = cd
	}
	cc := stat.Metadata.Get("Cache-Control")
	if o.CacheControl != "" {
		cc = o.CacheControl
	}
	if cc != "" {
		userMeta["Cache-Control"] = cc
	}

	dstOpts := minio.CopyDestOptions{
		Bucket:          d.config.BucketName,
		Object:          key,
		ReplaceMetadata: true,
		UserMetadata:    userMeta,
	}
	if stat.Size > d.maxSingleCopySize {
		return mapError("set_metadata", p, d.composeCopy(ctx, key, stat.Size, dstOpts))
	}

	_, err = d.client.CopyObject(ctx, dstOpts, minio.CopySrcOptions{
		Bucket: d.config.BucketName,
		Object: key,
	})
	return mapError("set_metadata", p, err)
}
