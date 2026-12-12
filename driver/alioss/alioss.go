// Package alioss 提供基于阿里云官方 alibabacloud-oss-go-sdk-v2（V4 签名）的 OSS 存储驱动。
package alioss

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

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/goairix/fs/v2"
)

const (
	defaultMaxSingleCopySize = 1 << 30  // AliOSS 单次 CopyObject 上限 1 GiB
	defaultCopyPartSize      = 64 << 20 // 分片拷贝默认 64 MiB
	maxDeleteBatchSize       = 1000
)

// Config 配置阿里云 OSS 存储驱动。
type Config struct {
	Region          string        // 必填，如 "cn-hangzhou"（OSS V4 签名必需）
	Endpoint        string        // 可选自定义 Endpoint；空时按 Region 自动推导
	AccessKeyID     string        // AccessKey ID
	SecretAccessKey string        // AccessKey Secret
	SecurityToken   string        // 可选临时 STS Token
	BucketName      string        // 必填，存储桶名称
	SubPath         string        // 可选子路径前缀（对外部透明）
	UsePathStyle    bool          // 是否使用路径风格访问
	AccessMode      fs.AccessMode // 访问模式

	// Transport 可选自定义 HTTP 传输；为 nil 时使用 SDK 默认传输。
	Transport http.RoundTripper
}

// Driver 实现 v2 文件系统与全部对象存储可选能力接口。
type Driver struct {
	client            *oss.Client
	credsProvider     credentials.CredentialsProvider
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

// New 创建阿里云 OSS 驱动实例。
func New(conf Config) (*Driver, error) {
	if strings.TrimSpace(conf.Region) == "" {
		return nil, fmt.Errorf("alioss: empty Region: %w", fs.ErrInvalidArgument)
	}
	if strings.TrimSpace(conf.BucketName) == "" {
		return nil, fmt.Errorf("alioss: empty BucketName: %w", fs.ErrInvalidArgument)
	}
	scope, err := fs.NewPathScope(conf.SubPath)
	if err != nil {
		return nil, err
	}

	cfg := oss.LoadDefaultConfig().
		WithRegion(conf.Region).
		WithSignatureVersion(oss.SignatureVersionV4).
		WithUsePathStyle(conf.UsePathStyle)

	if conf.Endpoint != "" {
		cfg.WithEndpoint(conf.Endpoint)
		if strings.HasPrefix(strings.ToLower(conf.Endpoint), "http://") {
			cfg.WithDisableSSL(true)
		}
	}
	var credsProvider credentials.CredentialsProvider
	if conf.AccessKeyID != "" || conf.SecretAccessKey != "" {
		if conf.SecurityToken != "" {
			credsProvider = credentials.NewStaticCredentialsProvider(conf.AccessKeyID, conf.SecretAccessKey, conf.SecurityToken)
		} else {
			credsProvider = credentials.NewStaticCredentialsProvider(conf.AccessKeyID, conf.SecretAccessKey)
		}
	} else {
		credsProvider = credentials.NewEnvironmentVariableCredentialsProvider()
	}
	cfg.WithCredentialsProvider(credsProvider)
	if conf.Transport != nil {
		cfg.WithHttpClient(&http.Client{
			Transport: conf.Transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		})
	}

	client := oss.NewClient(cfg)
	return &Driver{
		client:            client,
		credsProvider:     credsProvider,
		config:            conf,
		scope:             scope,
		maxSingleCopySize: defaultMaxSingleCopySize,
	}, nil
}

// Client 返回底层原生 *oss.Client，供调用方按需使用高级特性。
func (d *Driver) Client() *oss.Client {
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

	// 长度未知时委托 fs.Upload：<=1 片带精确长度回调 Put，>1 片自动并发分片
	if size < 0 {
		var upOpts []fs.UploadOption
		if o.ContentType != "" {
			upOpts = append(upOpts, fs.WithContentType(o.ContentType))
		}
		if o.ContentDisposition != "" {
			upOpts = append(upOpts, fs.WithContentDisposition(o.ContentDisposition))
		}
		if o.CacheControl != "" {
			upOpts = append(upOpts, fs.WithCacheControl(o.CacheControl))
		}
		if meta != nil {
			upOpts = append(upOpts, fs.WithMetadata(meta))
		}
		if o.StorageClass != "" {
			upOpts = append(upOpts, fs.WithStorageClass(o.StorageClass))
		}
		return fs.Upload(ctx, d, p, body, upOpts...)
	}

	if size == 0 {
		body = bytes.NewReader(nil)
	}

	req := &oss.PutObjectRequest{
		Bucket:        oss.Ptr(d.config.BucketName),
		Key:           oss.Ptr(key),
		Body:          body,
		ContentLength: oss.Ptr(size),
		ContentType:   oss.Ptr(fs.InferContentType(logical, o.ContentType)),
	}
	if o.ContentDisposition != "" {
		req.ContentDisposition = oss.Ptr(o.ContentDisposition)
	}
	if o.CacheControl != "" {
		req.CacheControl = oss.Ptr(o.CacheControl)
	}
	if len(meta) > 0 {
		req.Metadata = meta
	}
	if o.StorageClass != "" {
		req.StorageClass = toAliOSSStorageClass(o.StorageClass)
	}

	_, err = d.client.PutObject(ctx, req)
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

	req := &oss.GetObjectRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(key),
	}

	if o.Range != nil {
		if o.Range.Offset < 0 {
			return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
		}
		if o.Range.Length == 0 {
			head, herr := d.client.HeadObject(ctx, &oss.HeadObjectRequest{
				Bucket: oss.Ptr(d.config.BucketName),
				Key:    oss.Ptr(key),
			})
			if herr != nil {
				if isHTTPStatus(herr, http.StatusNotFound) {
					if isDir, _ := d.hasDir(ctx, key); isDir {
						return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
					}
				}
				return nil, mapError("get", p, herr)
			}
			if head == nil {
				return nil, fs.WrapPathError("get", p, fs.ErrNotFound)
			}
			if o.Range.Offset > head.ContentLength {
				return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
			}
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		req.RangeBehavior = oss.Ptr("standard")
		if o.Range.Length < 0 || o.Range.Offset > math.MaxInt64-o.Range.Length+1 {
			req.Range = oss.Ptr(fmt.Sprintf("bytes=%d-", o.Range.Offset))
		} else {
			req.Range = oss.Ptr(fmt.Sprintf("bytes=%d-%d", o.Range.Offset, o.Range.Offset+o.Range.Length-1))
		}
	}

	out, err := d.client.GetObject(ctx, req)
	if err != nil {
		if o.Range != nil && isHTTPStatus(err, http.StatusRequestedRangeNotSatisfiable) {
			head, herr := d.client.HeadObject(ctx, &oss.HeadObjectRequest{
				Bucket: oss.Ptr(d.config.BucketName),
				Key:    oss.Ptr(key),
			})
			if herr == nil && head != nil && o.Range.Offset == head.ContentLength {
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
			return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
		}
		if isHTTPStatus(err, http.StatusNotFound) {
			if isDir, _ := d.hasDir(ctx, key); isDir {
				return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
			}
		}
		return nil, mapError("get", p, err)
	}
	if out == nil || out.Body == nil {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	return out.Body, nil
}

func (d *Driver) hasDir(ctx context.Context, backendKey string) (bool, error) {
	prefix := strings.TrimRight(backendKey, "/") + "/"
	out, err := d.client.ListObjectsV2(ctx, &oss.ListObjectsV2Request{
		Bucket:    oss.Ptr(d.config.BucketName),
		Prefix:    oss.Ptr(prefix),
		Delimiter: oss.Ptr("/"),
		MaxKeys:   1,
	})
	if err != nil {
		return false, err
	}
	if out == nil {
		return false, nil
	}
	return len(out.Contents) > 0 || len(out.CommonPrefixes) > 0, nil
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

	head, err := d.client.HeadObject(ctx, &oss.HeadObjectRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(key),
	})
	if err == nil && head != nil {
		return &fs.ObjectInfo{
			Path:         logical,
			Name:         path.Base(logical),
			Size:         head.ContentLength,
			ModTime:      oss.ToTime(head.LastModified).UTC().Truncate(time.Second),
			IsDir:        false,
			ContentType:  oss.ToString(head.ContentType),
			ETag:         strings.Trim(oss.ToString(head.ETag), `"`),
			Mode:         0644,
			Metadata:     normalizeReturnedMeta(head.Metadata),
			StorageClass: fromAliOSSStorageClass(oss.ToString(head.StorageClass)),
		}, nil
	}
	if isHTTPStatus(err, http.StatusNotFound) {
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

	_, herr := d.client.HeadObject(ctx, &oss.HeadObjectRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(key),
	})
	if herr != nil {
		if isHTTPStatus(herr, http.StatusNotFound) {
			if isDir, derr := d.hasDir(ctx, key); derr == nil && isDir {
				return fs.WrapPathError("delete", p, fs.ErrIsDir)
			}
			return nil
		}
		return mapError("delete", p, herr)
	}

	_, err = d.client.DeleteObject(ctx, &oss.DeleteObjectRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(key),
	})
	return mapError("delete", p, err)
}

func (d *Driver) deleteKeys(ctx context.Context, op string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	for start := 0; start < len(keys); start += maxDeleteBatchSize {
		end := start + maxDeleteBatchSize
		if end > len(keys) {
			end = len(keys)
		}
		objs := make([]oss.DeleteObject, 0, end-start)
		for _, k := range keys[start:end] {
			objs = append(objs, oss.DeleteObject{Key: oss.Ptr(k)})
		}
		_, err := d.client.DeleteMultipleObjects(ctx, &oss.DeleteMultipleObjectsRequest{
			Bucket: oss.Ptr(d.config.BucketName),
			Delete: &oss.Delete{
				Objects: objs,
				Quiet:   true,
			},
		})
		if err != nil {
			return mapError(op, "", err)
		}
	}
	return nil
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
	return d.deleteKeys(ctx, "delete_batch", keys)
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

	head, err := d.client.HeadObject(ctx, &oss.HeadObjectRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(srcKey),
	})
	if err != nil {
		return mapError("copy", src, err)
	}
	if head == nil {
		return fs.WrapPathError("copy", src, fs.ErrNotFound)
	}
	if srcKey == dstKey {
		return nil
	}

	if head.ContentLength > d.maxSingleCopySize {
		return d.copyMultipart(ctx, "copy", dst, srcKey, dstKey, head.ContentLength,
			oss.ToString(head.ContentType),
			oss.ToString(head.ContentDisposition),
			oss.ToString(head.CacheControl),
			normalizeReturnedMeta(head.Metadata),
		)
	}

	_, err = d.client.CopyObject(ctx, &oss.CopyObjectRequest{
		Bucket:       oss.Ptr(d.config.BucketName),
		Key:          oss.Ptr(dstKey),
		SourceBucket: oss.Ptr(d.config.BucketName),
		SourceKey:    oss.Ptr(srcKey),
	})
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
	_, err = d.client.PutObject(ctx, &oss.PutObjectRequest{
		Bucket:        oss.Ptr(d.config.BucketName),
		Key:           oss.Ptr(prefix),
		Body:          bytes.NewReader(nil),
		ContentLength: oss.Ptr(int64(0)),
	})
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

	cursor := o.Cursor
	for {
		req := &oss.ListObjectsV2Request{
			Bucket:  oss.Ptr(d.config.BucketName),
			Prefix:  oss.Ptr(prefix),
			MaxKeys: int32(o.Limit),
		}
		if !o.Recursive {
			req.Delimiter = oss.Ptr("/")
		}
		if cursor != "" {
			req.ContinuationToken = oss.Ptr(cursor)
		}

		out, lerr := d.client.ListObjectsV2(ctx, req)
		if lerr != nil {
			return nil, mapError("list", dir, lerr)
		}
		if out == nil {
			return &fs.ListResult{}, nil
		}

		items := make([]fs.ObjectInfo, 0, len(out.Contents)+len(out.CommonPrefixes))
		for _, obj := range out.Contents {
			k := oss.ToString(obj.Key)
			if k == prefix || strings.HasSuffix(k, "/") {
				continue
			}
			logical, ok := d.scope.FromBackend(k)
			if !ok || logical == "" {
				continue
			}
			items = append(items, fs.ObjectInfo{
				Path:    logical,
				Name:    path.Base(logical),
				Size:    obj.Size,
				ModTime: oss.ToTime(obj.LastModified).UTC().Truncate(time.Second),
				IsDir:   false,
				ETag:    strings.Trim(oss.ToString(obj.ETag), `"`),
				Mode:    0644,
			})
		}
		if !o.Recursive {
			for _, cp := range out.CommonPrefixes {
				k := oss.ToString(cp.Prefix)
				logical, ok := d.scope.FromBackend(k)
				if !ok || logical == "" {
					continue
				}
				items = append(items, fs.ObjectInfo{
					Path:  logical,
					Name:  path.Base(logical),
					IsDir: true,
					Mode:  iofs.ModeDir | 0755,
				})
			}
		}

		sort.Slice(items, func(i, j int) bool {
			return items[i].Path < items[j].Path
		})

		hasMore := out.IsTruncated
		nextCursor := oss.ToString(out.NextContinuationToken)
		if len(items) == 0 && hasMore && nextCursor != "" && nextCursor != cursor {
			cursor = nextCursor
			continue
		}
		return &fs.ListResult{
			Items:      items,
			NextCursor: nextCursor,
			HasMore:    hasMore,
		}, nil
	}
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

	paginator := d.client.NewListObjectsV2Paginator(&oss.ListObjectsV2Request{
		Bucket: oss.Ptr(d.config.BucketName),
		Prefix: oss.Ptr(prefix),
	})
	for paginator.HasNext() {
		out, lerr := paginator.NextPage(ctx)
		if lerr != nil {
			return mapError("delete_dir", dir, lerr)
		}
		if out == nil {
			continue
		}
		keys := make([]string, 0, len(out.Contents))
		for _, obj := range out.Contents {
			keys = append(keys, oss.ToString(obj.Key))
		}
		if derr := d.deleteKeys(ctx, "delete_dir", keys); derr != nil {
			return derr
		}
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
	sem := make(chan struct{}, o.Concurrency)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
		found    bool
	)
	paginator := d.client.NewListObjectsV2Paginator(&oss.ListObjectsV2Request{
		Bucket: oss.Ptr(d.config.BucketName),
		Prefix: oss.Ptr(srcPrefix),
	})
loop:
	for paginator.HasNext() {
		errMu.Lock()
		failed := firstErr != nil
		errMu.Unlock()
		if failed || ctx.Err() != nil {
			break
		}
		out, lerr := paginator.NextPage(ctx)
		if lerr != nil {
			errMu.Lock()
			if firstErr == nil {
				firstErr = mapError("copy_dir", src, lerr)
			}
			errMu.Unlock()
			break
		}
		if out == nil {
			continue
		}
		for _, obj := range out.Contents {
			found = true
			errMu.Lock()
			failed = firstErr != nil
			errMu.Unlock()
			if failed || ctx.Err() != nil {
				break loop
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				break loop
			}
			k := oss.ToString(obj.Key)
			task := copyTask{
				srcKey: k,
				dstKey: dstPrefix + strings.TrimPrefix(k, srcPrefix),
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
					head, herr := d.client.HeadObject(ctx, &oss.HeadObjectRequest{
						Bucket: oss.Ptr(d.config.BucketName),
						Key:    oss.Ptr(tk.srcKey),
					})
					switch {
					case herr != nil:
						cerr = mapError("copy_dir", src, herr)
					case head == nil:
						cerr = fs.WrapPathError("copy_dir", src, fs.ErrNotFound)
					default:
						cerr = d.copyMultipart(ctx, "copy_dir", dst, tk.srcKey, tk.dstKey, tk.size,
							oss.ToString(head.ContentType),
							oss.ToString(head.ContentDisposition),
							oss.ToString(head.CacheControl),
							normalizeReturnedMeta(head.Metadata),
						)
					}
				} else {
					_, cobjErr := d.client.CopyObject(ctx, &oss.CopyObjectRequest{
						Bucket:       oss.Ptr(d.config.BucketName),
						Key:          oss.Ptr(tk.dstKey),
						SourceBucket: oss.Ptr(d.config.BucketName),
						SourceKey:    oss.Ptr(tk.srcKey),
					})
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

	head, err := d.client.HeadObject(ctx, &oss.HeadObjectRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(key),
	})
	if err != nil {
		return mapError("set_metadata", p, err)
	}
	if head == nil {
		return fs.WrapPathError("set_metadata", p, fs.ErrNotFound)
	}

	ct := oss.ToString(head.ContentType)
	if o.ContentType != "" {
		ct = o.ContentType
	}
	cd := oss.ToString(head.ContentDisposition)
	if o.ContentDisposition != "" {
		cd = o.ContentDisposition
	}
	cc := oss.ToString(head.CacheControl)
	if o.CacheControl != "" {
		cc = o.CacheControl
	}

	if head.ContentLength > d.maxSingleCopySize {
		return d.copyMultipart(ctx, "set_metadata", p, key, key, head.ContentLength, ct, cd, cc, validated)
	}

	req := &oss.CopyObjectRequest{
		Bucket:            oss.Ptr(d.config.BucketName),
		Key:               oss.Ptr(key),
		SourceBucket:      oss.Ptr(d.config.BucketName),
		SourceKey:         oss.Ptr(key),
		MetadataDirective: oss.Ptr("REPLACE"),
		Metadata:          validated,
	}
	if ct != "" {
		req.ContentType = oss.Ptr(ct)
	}
	if cd != "" {
		req.ContentDisposition = oss.Ptr(cd)
	}
	if cc != "" {
		req.CacheControl = oss.Ptr(cc)
	}

	_, err = d.client.CopyObject(ctx, req)
	return mapError("set_metadata", p, err)
}
