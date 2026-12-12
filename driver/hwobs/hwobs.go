// Package hwobs 提供基于华为云 OBS Go SDK 的对象存储驱动。
//
// 注意：华为云 OBS SDK 底层方法不接受单次请求级 context.Context。
// 本驱动在每次调用 SDK 前显式检查 ctx.Err()，但进行中的单次 HTTP 请求受限于底层 SDK 客户端配置，无法在传输中途由 ctx 立即打断。
package hwobs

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
	"github.com/huaweicloud/huaweicloud-sdk-go-obs/obs"
)

const (
	defaultMaxSingleCopySize = 5 << 30  // OBS 单次 CopyObject 上限 5 GiB
	defaultCopyPartSize      = 64 << 20 // 分片拷贝默认 64 MiB
	maxDeleteBatchSize       = 1000
)

// Config 配置华为云 OBS 存储驱动。
type Config struct {
	Endpoint        string        // 必填，如 "https://obs.cn-north-4.myhuaweicloud.com"
	AccessKeyID     string        // AccessKey
	SecretAccessKey string        // SecretKey
	SecurityToken   string        // 可选临时 STS Token
	BucketName      string        // 必填，存储桶名称
	SubPath         string        // 可选子路径前缀（对外部透明）
	UsePathStyle    bool          // 是否使用路径风格访问
	AccessMode      fs.AccessMode // 访问模式

	// Transport 可选自定义 HTTP 传输；为 nil 时使用 SDK 默认传输。
	Transport http.RoundTripper
}

// Driver 实现 v2 文件系统与全部对象存储可选能力接口。
// 受华为云 OBS SDK 限制，ctx 仅在每次 SDK 调用前检查，不直接注入底层单次请求。
type Driver struct {
	client            *obs.ObsClient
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

// New 创建华为云 OBS 驱动实例。
func New(conf Config) (*Driver, error) {
	if strings.TrimSpace(conf.Endpoint) == "" {
		return nil, fmt.Errorf("hwobs: empty Endpoint: %w", fs.ErrInvalidArgument)
	}
	if strings.TrimSpace(conf.BucketName) == "" {
		return nil, fmt.Errorf("hwobs: empty BucketName: %w", fs.ErrInvalidArgument)
	}
	scope, err := fs.NewPathScope(conf.SubPath)
	if err != nil {
		return nil, err
	}

	var client *obs.ObsClient
	switch {
	case conf.Transport != nil:
		httpClient := &http.Client{
			Transport: conf.Transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		if conf.SecurityToken != "" {
			client, err = obs.New(conf.AccessKeyID, conf.SecretAccessKey, conf.Endpoint,
				obs.WithPathStyle(conf.UsePathStyle),
				obs.WithSecurityToken(conf.SecurityToken),
				obs.WithHttpClient(httpClient),
			)
		} else {
			client, err = obs.New(conf.AccessKeyID, conf.SecretAccessKey, conf.Endpoint,
				obs.WithPathStyle(conf.UsePathStyle),
				obs.WithHttpClient(httpClient),
			)
		}
	case conf.SecurityToken != "":
		client, err = obs.New(conf.AccessKeyID, conf.SecretAccessKey, conf.Endpoint,
			obs.WithPathStyle(conf.UsePathStyle),
			obs.WithSecurityToken(conf.SecurityToken),
		)
	default:
		client, err = obs.New(conf.AccessKeyID, conf.SecretAccessKey, conf.Endpoint,
			obs.WithPathStyle(conf.UsePathStyle),
		)
	}
	if err != nil {
		return nil, err
	}
	return &Driver{
		client:            client,
		config:            conf,
		scope:             scope,
		maxSingleCopySize: defaultMaxSingleCopySize,
	}, nil
}

// Client 返回底层原生 *obs.ObsClient，供调用方按需使用高级特性。
func (d *Driver) Client() *obs.ObsClient {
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
	already := d.closed
	d.closed = true
	d.mu.Unlock()
	if !already && d.client != nil {
		d.client.Close()
	}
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
	} else {
		// 对非原生可测长 reader 套 io.LimitReader，确保 OBS SDK GetReaderLen 读取到精确 Content-Length；
		// 保留 *bytes.Reader / *bytes.Buffer / *strings.Reader 原型以维持 SDK 自动重试能力。
		switch v := body.(type) {
		case *bytes.Reader:
			if int64(v.Len()) != size {
				body = io.LimitReader(body, size)
			}
		case *bytes.Buffer:
			if int64(v.Len()) != size {
				body = io.LimitReader(body, size)
			}
		case *strings.Reader:
			if int64(v.Len()) != size {
				body = io.LimitReader(body, size)
			}
		default:
			body = io.LimitReader(body, size)
		}
	}

	input := &obs.PutObjectInput{}
	input.Bucket = d.config.BucketName
	input.Key = key
	input.Body = body
	input.ContentLength = size
	input.ContentType = fs.InferContentType(logical, o.ContentType)
	if o.ContentDisposition != "" {
		input.ContentDisposition = o.ContentDisposition
	}
	if o.CacheControl != "" {
		input.CacheControl = o.CacheControl
	}
	if len(meta) > 0 {
		input.Metadata = meta
	}
	if o.StorageClass != "" {
		input.StorageClass = toHWOBSStorageClass(o.StorageClass)
	}

	_, err = d.client.PutObject(input)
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

	input := &obs.GetObjectInput{}
	input.Bucket = d.config.BucketName
	input.Key = key

	var rangeHeader string
	if o.Range != nil {
		if o.Range.Offset < 0 {
			return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
		}
		if o.Range.Length == 0 {
			head, herr := d.client.GetObjectMetadata(&obs.GetObjectMetadataInput{
				Bucket: d.config.BucketName,
				Key:    key,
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
		if o.Range.Length < 0 || o.Range.Offset > math.MaxInt64-o.Range.Length+1 {
			rangeHeader = fmt.Sprintf("bytes=%d-", o.Range.Offset)
		} else {
			rangeHeader = fmt.Sprintf("bytes=%d-%d", o.Range.Offset, o.Range.Offset+o.Range.Length-1)
		}
	}

	var (
		out *obs.GetObjectOutput
	)
	if rangeHeader != "" {
		// 直接设置 Range 头以同时支持单字节区间（bytes=0-0）及开放末尾区间（bytes=N-）
		out, err = d.client.GetObject(input, obs.WithCustomHeader("Range", rangeHeader))
	} else {
		out, err = d.client.GetObject(input)
	}
	if err != nil {
		if o.Range != nil && isHTTPStatus(err, http.StatusRequestedRangeNotSatisfiable) {
			head, herr := d.client.GetObjectMetadata(&obs.GetObjectMetadataInput{
				Bucket: d.config.BucketName,
				Key:    key,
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
	if err := ctx.Err(); err != nil {
		return false, err
	}
	prefix := strings.TrimRight(backendKey, "/") + "/"
	input := &obs.ListObjectsInput{Bucket: d.config.BucketName}
	input.Prefix = prefix
	input.Delimiter = "/"
	input.MaxKeys = 1
	out, err := d.client.ListObjects(input)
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

	head, err := d.client.GetObjectMetadata(&obs.GetObjectMetadataInput{
		Bucket: d.config.BucketName,
		Key:    key,
	})
	if err == nil && head != nil {
		return &fs.ObjectInfo{
			Path:         logical,
			Name:         path.Base(logical),
			Size:         head.ContentLength,
			ModTime:      head.LastModified.UTC().Truncate(time.Second),
			IsDir:        false,
			ContentType:  head.ContentType,
			ETag:         strings.Trim(head.ETag, `"`),
			Mode:         0644,
			Metadata:     normalizeReturnedMeta(head.Metadata),
			StorageClass: fromHWOBSStorageClass(head.StorageClass),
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

	_, herr := d.client.GetObjectMetadata(&obs.GetObjectMetadataInput{
		Bucket: d.config.BucketName,
		Key:    key,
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

	_, err = d.client.DeleteObject(&obs.DeleteObjectInput{
		Bucket: d.config.BucketName,
		Key:    key,
	})
	return mapError("delete", p, err)
}

func (d *Driver) deleteKeys(ctx context.Context, op string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	var errs []error
	for start := 0; start < len(keys); start += maxDeleteBatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + maxDeleteBatchSize
		if end > len(keys) {
			end = len(keys)
		}
		objs := make([]obs.ObjectToDelete, 0, end-start)
		for _, k := range keys[start:end] {
			objs = append(objs, obs.ObjectToDelete{Key: k})
		}
		out, err := d.client.DeleteObjects(&obs.DeleteObjectsInput{
			Bucket:  d.config.BucketName,
			Quiet:   true,
			Objects: objs,
		})
		if err != nil {
			return mapError(op, "", err)
		}
		if out == nil {
			continue
		}
		for _, derr := range out.Errors {
			errs = append(errs, fmt.Errorf("delete %q (%s): %s", derr.Key, derr.Code, derr.Message))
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

	head, err := d.client.GetObjectMetadata(&obs.GetObjectMetadataInput{
		Bucket: d.config.BucketName,
		Key:    srcKey,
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
			head.ContentType,
			head.ContentDisposition,
			head.CacheControl,
			normalizeReturnedMeta(head.Metadata),
		)
	}

	input := &obs.CopyObjectInput{}
	input.Bucket = d.config.BucketName
	input.Key = dstKey
	input.CopySourceBucket = d.config.BucketName
	input.CopySourceKey = srcKey
	_, err = d.client.CopyObject(input)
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
	input := &obs.PutObjectInput{}
	input.Bucket = d.config.BucketName
	input.Key = prefix
	input.Body = bytes.NewReader(nil)
	input.ContentLength = 0
	_, err = d.client.PutObject(input)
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

	marker := o.Cursor
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		input := &obs.ListObjectsInput{
			Bucket: d.config.BucketName,
			Marker: marker,
		}
		input.Prefix = prefix
		input.MaxKeys = o.Limit
		if !o.Recursive {
			input.Delimiter = "/"
		}

		out, lerr := d.client.ListObjects(input)
		if lerr != nil {
			return nil, mapError("list", dir, lerr)
		}
		if out == nil {
			return &fs.ListResult{}, nil
		}

		items := make([]fs.ObjectInfo, 0, len(out.Contents)+len(out.CommonPrefixes))
		for _, obj := range out.Contents {
			k := obj.Key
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
				ModTime: obj.LastModified.UTC().Truncate(time.Second),
				IsDir:   false,
				ETag:    strings.Trim(obj.ETag, `"`),
				Mode:    0644,
			})
		}
		if !o.Recursive {
			for _, cp := range out.CommonPrefixes {
				logical, ok := d.scope.FromBackend(cp)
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
		nextCursor := out.NextMarker
		if nextCursor == "" && hasMore && len(out.Contents) > 0 {
			nextCursor = out.Contents[len(out.Contents)-1].Key
		}
		if len(items) == 0 && hasMore && nextCursor != "" && nextCursor != marker {
			marker = nextCursor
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

	input := &obs.ListObjectsInput{Bucket: d.config.BucketName}
	input.Prefix = prefix
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		out, lerr := d.client.ListObjects(input)
		if lerr != nil {
			return mapError("delete_dir", dir, lerr)
		}
		if out == nil {
			break
		}
		keys := make([]string, 0, len(out.Contents))
		for _, obj := range out.Contents {
			keys = append(keys, obj.Key)
		}
		if derr := d.deleteKeys(ctx, "delete_dir", keys); derr != nil {
			return derr
		}
		if !out.IsTruncated {
			break
		}
		next := out.NextMarker
		if next == "" && len(out.Contents) > 0 {
			next = out.Contents[len(out.Contents)-1].Key
		}
		if next == "" || next == input.Marker {
			break
		}
		input.Marker = next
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
	input := &obs.ListObjectsInput{Bucket: d.config.BucketName}
	input.Prefix = srcPrefix
loop:
	for {
		errMu.Lock()
		failed := firstErr != nil
		errMu.Unlock()
		if failed || ctx.Err() != nil {
			break
		}
		out, lerr := d.client.ListObjects(input)
		if lerr != nil {
			errMu.Lock()
			if firstErr == nil {
				firstErr = mapError("copy_dir", src, lerr)
			}
			errMu.Unlock()
			break
		}
		if out == nil {
			break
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
				if cerr := ctx.Err(); cerr != nil {
					return
				}
				var cerr error
				if tk.size > d.maxSingleCopySize {
					head, herr := d.client.GetObjectMetadata(&obs.GetObjectMetadataInput{
						Bucket: d.config.BucketName,
						Key:    tk.srcKey,
					})
					switch {
					case herr != nil:
						cerr = mapError("copy_dir", src, herr)
					case head == nil:
						cerr = fs.WrapPathError("copy_dir", src, fs.ErrNotFound)
					default:
						cerr = d.copyMultipart(ctx, "copy_dir", dst, tk.srcKey, tk.dstKey, tk.size,
							head.ContentType,
							head.ContentDisposition,
							head.CacheControl,
							normalizeReturnedMeta(head.Metadata),
						)
					}
				} else {
					cpInput := &obs.CopyObjectInput{}
					cpInput.Bucket = d.config.BucketName
					cpInput.Key = tk.dstKey
					cpInput.CopySourceBucket = d.config.BucketName
					cpInput.CopySourceKey = tk.srcKey
					_, cobjErr := d.client.CopyObject(cpInput)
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
		if !out.IsTruncated {
			break
		}
		next := out.NextMarker
		if next == "" && len(out.Contents) > 0 {
			next = out.Contents[len(out.Contents)-1].Key
		}
		if next == "" || next == input.Marker {
			break
		}
		input.Marker = next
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

	head, err := d.client.GetObjectMetadata(&obs.GetObjectMetadataInput{
		Bucket: d.config.BucketName,
		Key:    key,
	})
	if err != nil {
		return mapError("set_metadata", p, err)
	}
	if head == nil {
		return fs.WrapPathError("set_metadata", p, fs.ErrNotFound)
	}

	ct := head.ContentType
	if o.ContentType != "" {
		ct = o.ContentType
	}
	cd := head.ContentDisposition
	if o.ContentDisposition != "" {
		cd = o.ContentDisposition
	}
	cc := head.CacheControl
	if o.CacheControl != "" {
		cc = o.CacheControl
	}

	if head.ContentLength > d.maxSingleCopySize {
		return d.copyMultipart(ctx, "set_metadata", p, key, key, head.ContentLength, ct, cd, cc, validated)
	}

	input := &obs.CopyObjectInput{}
	input.Bucket = d.config.BucketName
	input.Key = key
	input.CopySourceBucket = d.config.BucketName
	input.CopySourceKey = key
	input.MetadataDirective = obs.ReplaceMetadata
	input.Metadata = validated
	if ct != "" {
		input.ContentType = ct
	}
	if cd != "" {
		input.ContentDisposition = cd
	}
	if cc != "" {
		input.CacheControl = cc
	}

	_, err = d.client.CopyObject(input)
	return mapError("set_metadata", p, err)
}
