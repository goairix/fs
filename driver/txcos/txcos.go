// Package txcos 提供基于腾讯云 COS Go SDK v5 的对象存储驱动。
package txcos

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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goairix/fs/v2"
	"github.com/tencentyun/cos-go-sdk-v5"
)

const (
	defaultMaxSingleCopySize = 5 << 30  // COS 单次 Copy 上限 5 GiB
	defaultCopyPartSize      = 64 << 20 // 分片拷贝默认 64 MiB
	maxDeleteBatchSize       = 1000
)

// Config 配置腾讯云 COS 存储驱动。
type Config struct {
	BucketURL    string        // 必填，如 "https://example-1250000000.cos.ap-guangzhou.myqcloud.com"
	SecretID     string        // SecretID
	SecretKey    string        // SecretKey
	SessionToken string        // 可选临时 STS Token
	SubPath      string        // 可选子路径前缀（对外部透明）
	AccessMode   fs.AccessMode // 访问模式

	// Transport 可选自定义 HTTP 传输；为 nil 时使用标准库默认传输。
	Transport http.RoundTripper
}

// Driver 实现 v2 文件系统与全部对象存储可选能力接口。
type Driver struct {
	client            *cos.Client
	ownedHTTPClient   *http.Client
	bucketURL         *url.URL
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

// New 创建腾讯云 COS 驱动实例。
func New(conf Config) (*Driver, error) {
	if strings.TrimSpace(conf.BucketURL) == "" {
		return nil, fmt.Errorf("txcos: empty BucketURL: %w", fs.ErrInvalidArgument)
	}
	u, err := url.Parse(strings.TrimRight(conf.BucketURL, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("txcos: invalid BucketURL %q: %w", conf.BucketURL, fs.ErrInvalidArgument)
	}
	scope, err := fs.NewPathScope(conf.SubPath)
	if err != nil {
		return nil, err
	}

	var ownedHTTPClient *http.Client
	transport := conf.Transport
	if transport == nil {
		ownedHTTPClient = &http.Client{
			Transport: http.DefaultTransport.(*http.Transport).Clone(),
		}
		transport = ownedHTTPClient.Transport
	}
	httpClient := &http.Client{
		Transport: &zeroBodyTransport{
			base: &cos.AuthorizationTransport{
				SecretID:     conf.SecretID,
				SecretKey:    conf.SecretKey,
				SessionToken: conf.SessionToken,
				Transport:    transport,
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	client := cos.NewClient(&cos.BaseURL{BucketURL: u}, httpClient)

	return &Driver{
		client:            client,
		ownedHTTPClient:   ownedHTTPClient,
		bucketURL:         u,
		config:            conf,
		scope:             scope,
		maxSingleCopySize: defaultMaxSingleCopySize,
	}, nil
}

// Client 返回底层原生 *cos.Client，供调用方按需使用高级特性。
func (d *Driver) Client() *cos.Client {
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
	if !already && d.ownedHTTPClient != nil {
		d.ownedHTTPClient.CloseIdleConnections()
	}
	return nil
}

func closeResponse(resp *cos.Response) {
	if resp != nil && resp.Response != nil && resp.Body != nil {
		// 排空残余响应体以允许 net/http 复用 HTTP/1.1 Keep-Alive TCP 连接
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}
}

// zeroBodyTransport 修正 cos-go-sdk-v5 在 0 字节 PUT 时因 TeeReader 包装导致退化为 chunked 的问题，
// 使 0 字节对象与目录占位符发送精确的 Content-Length: 0。
type zeroBodyTransport struct {
	base http.RoundTripper
}

func (t *zeroBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPut && req.ContentLength == 0 && req.Header.Get("Content-Length") == "0" && req.Body != nil && req.Body != http.NoBody {
		clone := req.Clone(req.Context())
		clone.Body = http.NoBody
		clone.ContentLength = 0
		return t.base.RoundTrip(clone)
	}
	return t.base.RoundTrip(req)
}

func escapePathSegments(key string) string {
	segments := strings.Split(key, "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	return strings.Join(segments, "/")
}

// copySource 构造不含协议头（同时兼容 http:// 与 https://）的 COS copy-source 路径。
func (d *Driver) copySource(key string) string {
	base := strings.TrimRight(d.bucketURL.Host+d.bucketURL.Path, "/")
	return base + "/" + escapePathSegments(key)
}

func buildCOSMetaHeader(meta fs.Metadata) *http.Header {
	if len(meta) == 0 {
		return nil
	}
	h := http.Header{}
	for k, v := range meta {
		h.Set("x-cos-meta-"+k, v)
	}
	return &h
}

func extractCOSMeta(h http.Header) fs.Metadata {
	var out fs.Metadata
	for k, vals := range h {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-cos-meta-") && len(vals) > 0 {
			if out == nil {
				out = make(fs.Metadata)
			}
			out[strings.TrimPrefix(lk, "x-cos-meta-")] = vals[0]
		}
	}
	return out
}

func parseTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, http.TimeFormat, time.RFC1123} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Truncate(time.Second)
		}
	}
	return time.Time{}
}

func headContentLength(resp *cos.Response) int64 {
	if resp == nil || resp.Response == nil {
		return 0
	}
	if resp.ContentLength >= 0 {
		return resp.ContentLength
	}
	if v := resp.Header.Get("Content-Length"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return 0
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

	// COS SDK 对 0 字节的 io.SectionReader 等实现存在长度判断问题，统一替换为 bytes.NewReader(nil)
	var extraHeader *http.Header
	if size == 0 {
		body = bytes.NewReader(nil)
		extraHeader = &http.Header{"Content-Length": {"0"}}
	}

	putOpt := &cos.ObjectPutOptions{
		ObjectPutHeaderOptions: &cos.ObjectPutHeaderOptions{
			ContentLength:      size,
			ContentType:        fs.InferContentType(logical, o.ContentType),
			ContentDisposition: o.ContentDisposition,
			CacheControl:       o.CacheControl,
			XCosMetaXXX:        buildCOSMetaHeader(meta),
			XCosStorageClass:   toTXCOSStorageClass(o.StorageClass),
			XOptionHeader:      extraHeader,
		},
	}

	resp, err := d.client.Object.Put(ctx, key, body, putOpt)
	closeResponse(resp)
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

	var getOpt *cos.ObjectGetOptions
	if o.Range != nil {
		if o.Range.Offset < 0 {
			return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
		}
		if o.Range.Length == 0 {
			head, herr := d.client.Object.Head(ctx, key, nil)
			closeResponse(head)
			if herr != nil {
				if isHTTPStatus(herr, http.StatusNotFound) {
					if isDir, _ := d.hasDir(ctx, key); isDir {
						return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
					}
				}
				return nil, mapError("get", p, herr)
			}
			if head == nil || head.Response == nil {
				return nil, fs.WrapPathError("get", p, fs.ErrNotFound)
			}
			if o.Range.Offset > headContentLength(head) {
				return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
			}
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		getOpt = &cos.ObjectGetOptions{}
		if o.Range.Length < 0 || o.Range.Offset > math.MaxInt64-o.Range.Length+1 {
			getOpt.Range = fmt.Sprintf("bytes=%d-", o.Range.Offset)
		} else {
			getOpt.Range = fmt.Sprintf("bytes=%d-%d", o.Range.Offset, o.Range.Offset+o.Range.Length-1)
		}
	}

	resp, err := d.client.Object.Get(ctx, key, getOpt)
	if err != nil {
		closeResponse(resp)
		if o.Range != nil && isHTTPStatus(err, http.StatusRequestedRangeNotSatisfiable) {
			head, herr := d.client.Object.Head(ctx, key, nil)
			closeResponse(head)
			if herr == nil && head != nil && head.Response != nil && o.Range.Offset == headContentLength(head) {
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
	if resp == nil || resp.Response == nil || resp.Body == nil {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	return resp.Body, nil
}

func (d *Driver) hasDir(ctx context.Context, backendKey string) (bool, error) {
	prefix := strings.TrimRight(backendKey, "/") + "/"
	res, resp, err := d.client.Bucket.Get(ctx, &cos.BucketGetOptions{
		Prefix:    prefix,
		Delimiter: "/",
		MaxKeys:   1,
	})
	closeResponse(resp)
	if err != nil {
		return false, err
	}
	if res == nil {
		return false, nil
	}
	return len(res.Contents) > 0 || len(res.CommonPrefixes) > 0, nil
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

	head, err := d.client.Object.Head(ctx, key, nil)
	closeResponse(head)
	if err == nil && head != nil && head.Response != nil {
		return &fs.ObjectInfo{
			Path:         logical,
			Name:         path.Base(logical),
			Size:         headContentLength(head),
			ModTime:      parseTime(head.Header.Get("Last-Modified")),
			IsDir:        false,
			ContentType:  head.Header.Get("Content-Type"),
			ETag:         strings.Trim(head.Header.Get("ETag"), `"`),
			Mode:         0644,
			Metadata:     extractCOSMeta(head.Header),
			StorageClass: fromTXCOSStorageClass(head.Header.Get("x-cos-storage-class")),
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

	head, herr := d.client.Object.Head(ctx, key, nil)
	closeResponse(head)
	if herr != nil {
		if isHTTPStatus(herr, http.StatusNotFound) {
			if isDir, derr := d.hasDir(ctx, key); derr == nil && isDir {
				return fs.WrapPathError("delete", p, fs.ErrIsDir)
			}
			return nil
		}
		return mapError("delete", p, herr)
	}

	resp, err := d.client.Object.Delete(ctx, key)
	closeResponse(resp)
	return mapError("delete", p, err)
}

func (d *Driver) deleteKeys(ctx context.Context, op string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	var errs []error
	for start := 0; start < len(keys); start += maxDeleteBatchSize {
		end := start + maxDeleteBatchSize
		if end > len(keys) {
			end = len(keys)
		}
		objs := make([]cos.Object, 0, end-start)
		for _, k := range keys[start:end] {
			objs = append(objs, cos.Object{Key: k})
		}
		out, resp, err := d.client.Object.DeleteMulti(ctx, &cos.ObjectDeleteMultiOptions{
			Quiet:   true,
			Objects: objs,
		})
		closeResponse(resp)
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

	head, err := d.client.Object.Head(ctx, srcKey, nil)
	closeResponse(head)
	if err != nil {
		return mapError("copy", src, err)
	}
	if head == nil || head.Response == nil {
		return fs.WrapPathError("copy", src, fs.ErrNotFound)
	}
	if srcKey == dstKey {
		return nil
	}

	size := headContentLength(head)
	if size > d.maxSingleCopySize {
		return d.copyMultipart(ctx, "copy", dst, srcKey, dstKey, size,
			head.Header.Get("Content-Type"),
			head.Header.Get("Content-Disposition"),
			head.Header.Get("Cache-Control"),
			extractCOSMeta(head.Header),
		)
	}

	_, resp, err := d.client.Object.Copy(ctx, dstKey, d.copySource(srcKey), nil)
	closeResponse(resp)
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
	resp, err := d.client.Object.Put(ctx, prefix, bytes.NewReader(nil), &cos.ObjectPutOptions{
		ObjectPutHeaderOptions: &cos.ObjectPutHeaderOptions{
			ContentLength: 0,
			XOptionHeader: &http.Header{"Content-Length": {"0"}},
		},
	})
	closeResponse(resp)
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
		opt := &cos.BucketGetOptions{
			Prefix:  prefix,
			Marker:  marker,
			MaxKeys: o.Limit,
		}
		if !o.Recursive {
			opt.Delimiter = "/"
		}

		res, resp, lerr := d.client.Bucket.Get(ctx, opt)
		closeResponse(resp)
		if lerr != nil {
			return nil, mapError("list", dir, lerr)
		}
		if res == nil {
			return &fs.ListResult{}, nil
		}

		items := make([]fs.ObjectInfo, 0, len(res.Contents)+len(res.CommonPrefixes))
		for _, obj := range res.Contents {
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
				ModTime: parseTime(obj.LastModified),
				IsDir:   false,
				ETag:    strings.Trim(obj.ETag, `"`),
				Mode:    0644,
			})
		}
		if !o.Recursive {
			for _, cp := range res.CommonPrefixes {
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

		hasMore := res.IsTruncated
		nextCursor := res.NextMarker
		if nextCursor == "" && hasMore && len(res.Contents) > 0 {
			nextCursor = res.Contents[len(res.Contents)-1].Key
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

	opt := &cos.BucketGetOptions{Prefix: prefix}
	for {
		res, resp, lerr := d.client.Bucket.Get(ctx, opt)
		closeResponse(resp)
		if lerr != nil {
			return mapError("delete_dir", dir, lerr)
		}
		if res == nil {
			break
		}
		keys := make([]string, 0, len(res.Contents))
		for _, obj := range res.Contents {
			keys = append(keys, obj.Key)
		}
		if derr := d.deleteKeys(ctx, "delete_dir", keys); derr != nil {
			return derr
		}
		if !res.IsTruncated {
			break
		}
		next := res.NextMarker
		if next == "" && len(res.Contents) > 0 {
			next = res.Contents[len(res.Contents)-1].Key
		}
		if next == "" || next == opt.Marker {
			break
		}
		opt.Marker = next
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
	opt := &cos.BucketGetOptions{Prefix: srcPrefix}
loop:
	for {
		errMu.Lock()
		failed := firstErr != nil
		errMu.Unlock()
		if failed || ctx.Err() != nil {
			break
		}
		res, resp, lerr := d.client.Bucket.Get(ctx, opt)
		closeResponse(resp)
		if lerr != nil {
			errMu.Lock()
			if firstErr == nil {
				firstErr = mapError("copy_dir", src, lerr)
			}
			errMu.Unlock()
			break
		}
		if res == nil {
			break
		}
		for _, obj := range res.Contents {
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
				var cerr error
				if tk.size > d.maxSingleCopySize {
					head, herr := d.client.Object.Head(ctx, tk.srcKey, nil)
					closeResponse(head)
					switch {
					case herr != nil:
						cerr = mapError("copy_dir", src, herr)
					case head == nil || head.Response == nil:
						cerr = fs.WrapPathError("copy_dir", src, fs.ErrNotFound)
					default:
						cerr = d.copyMultipart(ctx, "copy_dir", dst, tk.srcKey, tk.dstKey, tk.size,
							head.Header.Get("Content-Type"),
							head.Header.Get("Content-Disposition"),
							head.Header.Get("Cache-Control"),
							extractCOSMeta(head.Header),
						)
					}
				} else {
					_, cresp, cobjErr := d.client.Object.Copy(ctx, tk.dstKey, d.copySource(tk.srcKey), nil)
					closeResponse(cresp)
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
		if !res.IsTruncated {
			break
		}
		next := res.NextMarker
		if next == "" && len(res.Contents) > 0 {
			next = res.Contents[len(res.Contents)-1].Key
		}
		if next == "" || next == opt.Marker {
			break
		}
		opt.Marker = next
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

	head, err := d.client.Object.Head(ctx, key, nil)
	closeResponse(head)
	if err != nil {
		return mapError("set_metadata", p, err)
	}
	if head == nil || head.Response == nil {
		return fs.WrapPathError("set_metadata", p, fs.ErrNotFound)
	}

	ct := head.Header.Get("Content-Type")
	if o.ContentType != "" {
		ct = o.ContentType
	}
	cd := head.Header.Get("Content-Disposition")
	if o.ContentDisposition != "" {
		cd = o.ContentDisposition
	}
	cc := head.Header.Get("Cache-Control")
	if o.CacheControl != "" {
		cc = o.CacheControl
	}

	size := headContentLength(head)
	if size > d.maxSingleCopySize {
		return d.copyMultipart(ctx, "set_metadata", p, key, key, size, ct, cd, cc, validated)
	}

	copyOpt := &cos.ObjectCopyOptions{
		ObjectCopyHeaderOptions: &cos.ObjectCopyHeaderOptions{
			XCosMetadataDirective: "Replaced",
			ContentType:           ct,
			ContentDisposition:    cd,
			CacheControl:          cc,
			XCosMetaXXX:           buildCOSMetaHeader(validated),
		},
	}

	_, resp, err := d.client.Object.Copy(ctx, key, d.copySource(key), copyOpt)
	closeResponse(resp)
	return mapError("set_metadata", p, err)
}
