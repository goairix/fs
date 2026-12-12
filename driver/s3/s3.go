// Package s3 提供基于 AWS SDK for Go v2 的 S3 及 S3 兼容对象存储驱动。
package s3

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 DeleteObjects 协议要求 Content-MD5 完整性校验头
	"encoding/base64"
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

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/goairix/fs/v2"
)

const (
	defaultMaxSingleCopySize = 5 << 30  // S3 单次 CopyObject 上限 5 GiB
	defaultCopyPartSize      = 64 << 20 // 分片拷贝默认 64 MiB
	maxDeleteBatchSize       = 1000
)

// Config 配置 S3 存储驱动。
type Config struct {
	Region          string        // AWS 区域
	Endpoint        string        // 可选自定义 S3 兼容服务地址
	AccessKeyID     string        // AccessKey
	SecretAccessKey string        // SecretKey
	SessionToken    string        // 可选临时 STS Token
	BucketName      string        // 存储桶名称（必填）
	SubPath         string        // 可选子路径前缀（对外部透明）
	UsePathStyle    bool          // 是否使用路径风格访问
	AccessMode      fs.AccessMode // 访问模式

	// Transport 可选自定义 HTTP 传输；为 nil 时使用 SDK 默认传输。
	Transport http.RoundTripper

	// RequestChecksumCalculation 与 ResponseChecksumValidation 可选；
	// 配置自定义 Endpoint 且未显式指定时默认按 WhenRequired 处理以兼容 S3 兼容服务。
	RequestChecksumCalculation aws.RequestChecksumCalculation
	ResponseChecksumValidation aws.ResponseChecksumValidation
}

// Driver 实现 v2 文件系统与全部对象存储可选能力接口。
type Driver struct {
	client            *s3.Client
	presigner         *s3.PresignClient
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

// New 创建 S3 驱动实例。
func New(conf Config) (*Driver, error) {
	if strings.TrimSpace(conf.BucketName) == "" {
		return nil, fmt.Errorf("s3: empty BucketName: %w", fs.ErrInvalidArgument)
	}
	scope, err := fs.NewPathScope(conf.SubPath)
	if err != nil {
		return nil, err
	}

	var loadOpts []func(*config.LoadOptions) error
	if conf.Region != "" {
		loadOpts = append(loadOpts, config.WithRegion(conf.Region))
	}
	if conf.AccessKeyID != "" || conf.SecretAccessKey != "" {
		loadOpts = append(loadOpts, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(conf.AccessKeyID, conf.SecretAccessKey, conf.SessionToken),
		))
	}

	reqChecksum := conf.RequestChecksumCalculation
	respChecksum := conf.ResponseChecksumValidation
	if conf.Endpoint != "" {
		if reqChecksum == 0 {
			reqChecksum = aws.RequestChecksumCalculationWhenRequired
		}
		if respChecksum == 0 {
			respChecksum = aws.ResponseChecksumValidationWhenRequired
		}
	}
	if reqChecksum != 0 {
		loadOpts = append(loadOpts, config.WithRequestChecksumCalculation(reqChecksum))
	}
	if respChecksum != 0 {
		loadOpts = append(loadOpts, config.WithResponseChecksumValidation(respChecksum))
	}

	awsCfg, err := config.LoadDefaultConfig(context.Background(), loadOpts...)
	if err != nil {
		return nil, err
	}
	if conf.Endpoint != "" {
		awsCfg.BaseEndpoint = aws.String(conf.Endpoint)
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = conf.UsePathStyle
		if conf.Transport != nil {
			o.HTTPClient = &http.Client{
				Transport: conf.Transport,
				// 与 AWS SDK 保持一致：仅允许保留请求方法的 307/308 重定向，且跨域时剥离安全令牌。
				CheckRedirect: func(req *http.Request, via []*http.Request) error {
					if req.Response == nil || (req.Response.StatusCode != http.StatusTemporaryRedirect && req.Response.StatusCode != http.StatusPermanentRedirect) {
						return http.ErrUseLastResponse
					}
					if len(via) > 0 && via[len(via)-1].URL.Host != req.URL.Host {
						req.Header.Del("X-Amz-Security-Token")
					}
					return nil
				},
			}
		}
	})

	return &Driver{
		client:            client,
		presigner:         s3.NewPresignClient(client),
		config:            conf,
		scope:             scope,
		maxSingleCopySize: defaultMaxSingleCopySize,
	}, nil
}

// Client 返回底层原生 *s3.Client，供调用方按需使用高级特性。
func (d *Driver) Client() *s3.Client {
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

func (d *Driver) copySource(key string) string {
	return fmt.Sprintf("%s/%s", d.config.BucketName, escapePathSegments(key))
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

	// 长度仍然未知时委托 fs.Upload：<=1 片时带精确长度回调 Put，>1 片时自动并发分片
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

	var apiOpts []func(*s3.Options)
	if size == 0 {
		body = bytes.NewReader(nil)
	} else if _, ok := body.(io.ReadSeeker); !ok {
		apiOpts = append(apiOpts,
			func(so *s3.Options) {
				so.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			},
			s3.WithAPIOptions(v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware),
		)
	}

	input := &s3.PutObjectInput{
		Bucket:        aws.String(d.config.BucketName),
		Key:           aws.String(key),
		Body:          body,
		ContentLength: aws.Int64(size),
		ContentType:   aws.String(fs.InferContentType(logical, o.ContentType)),
	}
	if o.ContentDisposition != "" {
		input.ContentDisposition = aws.String(o.ContentDisposition)
	}
	if o.CacheControl != "" {
		input.CacheControl = aws.String(o.CacheControl)
	}
	if len(meta) > 0 {
		input.Metadata = meta
	}
	if o.StorageClass != "" {
		input.StorageClass = toS3StorageClass(o.StorageClass)
	}

	_, err = d.client.PutObject(ctx, input, apiOpts...)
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

	input := &s3.GetObjectInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(key),
	}

	if o.Range != nil {
		if o.Range.Offset < 0 {
			return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
		}
		if o.Range.Length == 0 {
			head, herr := d.client.HeadObject(ctx, &s3.HeadObjectInput{
				Bucket: aws.String(d.config.BucketName),
				Key:    aws.String(key),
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
			if o.Range.Offset > aws.ToInt64(head.ContentLength) {
				return nil, fs.WrapPathError("get", p, fs.ErrInvalidRange)
			}
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		if o.Range.Length < 0 || o.Range.Offset > math.MaxInt64-o.Range.Length+1 {
			input.Range = aws.String(fmt.Sprintf("bytes=%d-", o.Range.Offset))
		} else {
			input.Range = aws.String(fmt.Sprintf("bytes=%d-%d", o.Range.Offset, o.Range.Offset+o.Range.Length-1))
		}
	}

	out, err := d.client.GetObject(ctx, input)
	if err != nil {
		if o.Range != nil && isHTTPStatus(err, http.StatusRequestedRangeNotSatisfiable) {
			// Offset == Size 按契约返回空流，Offset > Size 返回 ErrInvalidRange
			head, herr := d.client.HeadObject(ctx, &s3.HeadObjectInput{
				Bucket: aws.String(d.config.BucketName),
				Key:    aws.String(key),
			})
			if herr == nil && head != nil && o.Range.Offset == aws.ToInt64(head.ContentLength) {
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
	out, err := d.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:    aws.String(d.config.BucketName),
		Prefix:    aws.String(prefix),
		Delimiter: aws.String("/"),
		MaxKeys:   aws.Int32(1),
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

	head, err := d.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(key),
	})
	if err == nil && head != nil {
		return &fs.ObjectInfo{
			Path:         logical,
			Name:         path.Base(logical),
			Size:         aws.ToInt64(head.ContentLength),
			ModTime:      aws.ToTime(head.LastModified).UTC().Truncate(time.Second),
			IsDir:        false,
			ContentType:  aws.ToString(head.ContentType),
			ETag:         strings.Trim(aws.ToString(head.ETag), `"`),
			Mode:         0644,
			Metadata:     normalizeReturnedMeta(head.Metadata),
			StorageClass: fromS3StorageClass(head.StorageClass),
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

	// 若对象不存在但存在同名目录，按契约返回 ErrIsDir
	_, herr := d.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(key),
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

	_, err = d.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(key),
	})
	return mapError("delete", p, err)
}

// withContentMD5Middleware 为自定义 S3 兼容端点（如早期 MinIO、COS、OSS、Ceph、R2 等）上的
// DeleteObjects 请求注入 Content-MD5 并移除默认 CRC32 灵活校验头。
// aws-sdk-go-v2 v1.73+ 默认对 DeleteObjects 仅发 x-amz-checksum-crc32 而不发 Content-MD5，
// 部分 S3 兼容服务端会返回 400 MissingContentMD5。
func withContentMD5Middleware(stack *middleware.Stack) error {
	return stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc(
		"FSContentMD5",
		func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
			req, ok := in.Request.(*smithyhttp.Request)
			if !ok {
				return next.HandleFinalize(ctx, in)
			}
			stream := req.GetStream()
			if stream == nil {
				return next.HandleFinalize(ctx, in)
			}
			body, err := io.ReadAll(stream)
			if err != nil {
				return middleware.FinalizeOutput{}, middleware.Metadata{}, err
			}
			req, err = req.SetStream(bytes.NewReader(body))
			if err != nil {
				return middleware.FinalizeOutput{}, middleware.Metadata{}, err
			}
			sum := md5.Sum(body) //nolint:gosec // S3 DeleteObjects 协议要求 Content-MD5 完整性校验头
			req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
			req.Header.Del("X-Amz-Checksum-Crc32")
			req.Header.Del("X-Amz-Sdk-Checksum-Algorithm")
			in.Request = req
			return next.HandleFinalize(ctx, in)
		},
	), "Signing", middleware.Before)
}

func (d *Driver) deleteKeys(ctx context.Context, op string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	var apiOpts []func(*s3.Options)
	if d.config.Endpoint != "" {
		apiOpts = append(apiOpts, s3.WithAPIOptions(withContentMD5Middleware))
	}
	var errs []error
	for start := 0; start < len(keys); start += maxDeleteBatchSize {
		end := start + maxDeleteBatchSize
		if end > len(keys) {
			end = len(keys)
		}
		objs := make([]types.ObjectIdentifier, 0, end-start)
		for _, k := range keys[start:end] {
			objs = append(objs, types.ObjectIdentifier{Key: aws.String(k)})
		}
		out, err := d.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(d.config.BucketName),
			Delete: &types.Delete{
				Objects: objs,
				Quiet:   aws.Bool(true),
			},
		}, apiOpts...)
		if err != nil {
			return mapError(op, "", err)
		}
		if out == nil {
			continue
		}
		for _, derr := range out.Errors {
			errs = append(errs, fmt.Errorf("delete %q (%s): %s",
				aws.ToString(derr.Key), aws.ToString(derr.Code), aws.ToString(derr.Message)))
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

	head, err := d.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(srcKey),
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

	size := aws.ToInt64(head.ContentLength)
	if size > d.maxSingleCopySize {
		return d.copyMultipart(ctx, "copy", dst, srcKey, dstKey, size,
			aws.ToString(head.ContentType),
			aws.ToString(head.ContentDisposition),
			aws.ToString(head.CacheControl),
			normalizeReturnedMeta(head.Metadata),
		)
	}

	_, err = d.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String(d.config.BucketName),
		Key:        aws.String(dstKey),
		CopySource: aws.String(d.copySource(srcKey)),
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
	_, err = d.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(d.config.BucketName),
		Key:           aws.String(prefix),
		Body:          bytes.NewReader(nil),
		ContentLength: aws.Int64(0),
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
		input := &s3.ListObjectsV2Input{
			Bucket:  aws.String(d.config.BucketName),
			Prefix:  aws.String(prefix),
			MaxKeys: aws.Int32(int32(o.Limit)),
		}
		if !o.Recursive {
			input.Delimiter = aws.String("/")
		}
		if cursor != "" {
			input.ContinuationToken = aws.String(cursor)
		}

		out, lerr := d.client.ListObjectsV2(ctx, input)
		if lerr != nil {
			return nil, mapError("list", dir, lerr)
		}
		if out == nil {
			return &fs.ListResult{}, nil
		}

		items := make([]fs.ObjectInfo, 0, len(out.Contents)+len(out.CommonPrefixes))
		for _, obj := range out.Contents {
			k := aws.ToString(obj.Key)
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
				Size:    aws.ToInt64(obj.Size),
				ModTime: aws.ToTime(obj.LastModified).UTC().Truncate(time.Second),
				IsDir:   false,
				ETag:    strings.Trim(aws.ToString(obj.ETag), `"`),
				Mode:    0644,
			})
		}
		if !o.Recursive {
			for _, cp := range out.CommonPrefixes {
				k := aws.ToString(cp.Prefix)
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

		hasMore := aws.ToBool(out.IsTruncated)
		nextCursor := aws.ToString(out.NextContinuationToken)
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

	paginator := s3.NewListObjectsV2Paginator(d.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(d.config.BucketName),
		Prefix: aws.String(prefix),
	})
	for paginator.HasMorePages() {
		out, lerr := paginator.NextPage(ctx)
		if lerr != nil {
			return mapError("delete_dir", dir, lerr)
		}
		if out == nil {
			continue
		}
		keys := make([]string, 0, len(out.Contents))
		for _, obj := range out.Contents {
			keys = append(keys, aws.ToString(obj.Key))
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
	paginator := s3.NewListObjectsV2Paginator(d.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(d.config.BucketName),
		Prefix: aws.String(srcPrefix),
	})
loop:
	for paginator.HasMorePages() {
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
			k := aws.ToString(obj.Key)
			task := copyTask{
				srcKey: k,
				dstKey: dstPrefix + strings.TrimPrefix(k, srcPrefix),
				size:   aws.ToInt64(obj.Size),
			}
			wg.Add(1)
			go func(tk copyTask) {
				defer func() {
					<-sem
					wg.Done()
				}()
				var cerr error
				if tk.size > d.maxSingleCopySize {
					head, herr := d.client.HeadObject(ctx, &s3.HeadObjectInput{
						Bucket: aws.String(d.config.BucketName),
						Key:    aws.String(tk.srcKey),
					})
					switch {
					case herr != nil:
						cerr = mapError("copy_dir", src, herr)
					case head == nil:
						cerr = fs.WrapPathError("copy_dir", src, fs.ErrNotFound)
					default:
						cerr = d.copyMultipart(ctx, "copy_dir", dst, tk.srcKey, tk.dstKey, tk.size,
							aws.ToString(head.ContentType),
							aws.ToString(head.ContentDisposition),
							aws.ToString(head.CacheControl),
							normalizeReturnedMeta(head.Metadata),
						)
					}
				} else {
					_, cobjErr := d.client.CopyObject(ctx, &s3.CopyObjectInput{
						Bucket:     aws.String(d.config.BucketName),
						Key:        aws.String(tk.dstKey),
						CopySource: aws.String(d.copySource(tk.srcKey)),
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

	// 读取当前系统属性并在未显式覆盖时原样保留，避免 REPLACE 清空 Content-Type 等头
	head, err := d.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(key),
	})
	if err != nil {
		return mapError("set_metadata", p, err)
	}
	if head == nil {
		return fs.WrapPathError("set_metadata", p, fs.ErrNotFound)
	}

	ct := aws.ToString(head.ContentType)
	if o.ContentType != "" {
		ct = o.ContentType
	}
	cd := aws.ToString(head.ContentDisposition)
	if o.ContentDisposition != "" {
		cd = o.ContentDisposition
	}
	cc := aws.ToString(head.CacheControl)
	if o.CacheControl != "" {
		cc = o.CacheControl
	}

	size := aws.ToInt64(head.ContentLength)
	if size > d.maxSingleCopySize {
		return d.copyMultipart(ctx, "set_metadata", p, key, key, size, ct, cd, cc, validated)
	}

	input := &s3.CopyObjectInput{
		Bucket:            aws.String(d.config.BucketName),
		Key:               aws.String(key),
		CopySource:        aws.String(d.copySource(key)),
		MetadataDirective: types.MetadataDirectiveReplace,
		Metadata:          validated,
	}
	if ct != "" {
		input.ContentType = aws.String(ct)
	}
	if cd != "" {
		input.ContentDisposition = aws.String(cd)
	}
	if cc != "" {
		input.CacheControl = aws.String(cc)
	}

	_, err = d.client.CopyObject(ctx, input)
	return mapError("set_metadata", p, err)
}
