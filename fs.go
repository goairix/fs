package fs

import (
	"context"
	"io"
	iofs "io/fs"
)

// FS 核心文件系统接口，所有驱动必须完整实现。
// v2 期间本接口保持冻结，新增能力通过独立可选接口或根模块辅助函数提供。
type FS interface {
	Put(ctx context.Context, path string, r io.Reader, opts ...PutOption) error
	Get(ctx context.Context, path string, opts ...GetOption) (io.ReadCloser, error)
	Stat(ctx context.Context, path string) (*ObjectInfo, error)
	Exists(ctx context.Context, path string) (bool, error)
	Delete(ctx context.Context, path string) error
	Copy(ctx context.Context, src, dst string) error
	Move(ctx context.Context, src, dst string) error

	List(ctx context.Context, dir string, opts ...ListOption) (*ListResult, error)
	Mkdir(ctx context.Context, dir string) error
	DeleteDir(ctx context.Context, dir string, opts ...DirOption) error
	CopyDir(ctx context.Context, src, dst string, opts ...DirOption) error
	MoveDir(ctx context.Context, src, dst string, opts ...DirOption) error

	Close() error
}

// MultipartUploader 分片上传能力接口。
type MultipartUploader interface {
	InitMultipart(ctx context.Context, path string, opts ...MultipartInitOption) (string, error)
	UploadPart(ctx context.Context, path, uploadID string, partNumber int, r io.Reader, size int64) (MultipartPart, error)
	CompleteMultipart(ctx context.Context, path, uploadID string, parts []MultipartPart) error
	AbortMultipart(ctx context.Context, path, uploadID string) error
	ListMultiparts(ctx context.Context, opts ...MultipartListOption) ([]MultipartUpload, error)
	ListParts(ctx context.Context, path, uploadID string) ([]MultipartPart, error)
}

// URLResolver 生成对象的访问地址并支持从 URL 反解逻辑路径。
type URLResolver interface {
	URL(ctx context.Context, path string, opts ...URLOption) (string, error)
	ParsePath(rawURL string) (string, error)
}

// URLSigner 生成有时效的预签名 GET/PUT 地址。
type URLSigner interface {
	SignGetURL(ctx context.Context, path string, opts ...URLOption) (string, error)
	SignPutURL(ctx context.Context, path string, opts ...URLOption) (string, error)
}

// MetadataUpdater 对象用户自定义元数据读写能力。
type MetadataUpdater interface {
	GetMetadata(ctx context.Context, path string) (Metadata, error)
	SetMetadata(ctx context.Context, path string, metadata Metadata, opts ...MetadataOption) error
}

// BatchDeleter 批量删除能力接口。
type BatchDeleter interface {
	DeleteBatch(ctx context.Context, paths []string) error
}

// File 本地/POSIX 原生文件句柄接口。
type File interface {
	io.Reader
	io.Writer
	io.Seeker
	io.ReaderAt
	io.WriterAt
	io.Closer
	Stat() (iofs.FileInfo, error)
}

// NativeFileFS 原生文件句柄打开能力（仅本地/POSIX 类驱动实现）。
type NativeFileFS interface {
	OpenFile(ctx context.Context, path string, flag int, perm iofs.FileMode) (File, error)
}

// PostPolicySigner 生成浏览器/客户端表单直传所需的 POST Policy 与签名字段。
type PostPolicySigner interface {
	SignPostPolicy(ctx context.Context, path string, opts ...PostPolicyOption) (*PostPolicy, error)
}

// Tagger 对象标签读写与删除能力接口。
type Tagger interface {
	GetTags(ctx context.Context, path string) (Tags, error)
	SetTags(ctx context.Context, path string, tags Tags) error
	DeleteTags(ctx context.Context, path string) error
}

// 可选能力委托探测接口。装饰器（如 fs.Sub、otel.Wrap 或业务自定义中间件）可仅直接实现 fs.FS，
// 并按需实现下述 Provider 接口，由 fs.As* 自动穿透探测，避免组合类型爆炸。
//
// 实现约束：AsXxx() 内部只能作用于被包装的底层 FS，禁止对自身调用 fs.AsXxx(self)（否则会无限递归）。
type (
	MultipartUploaderProvider interface {
		AsMultipartUploader() (MultipartUploader, bool)
	}
	URLResolverProvider     interface{ AsURLResolver() (URLResolver, bool) }
	URLSignerProvider       interface{ AsURLSigner() (URLSigner, bool) }
	MetadataUpdaterProvider interface {
		AsMetadataUpdater() (MetadataUpdater, bool)
	}
	BatchDeleterProvider     interface{ AsBatchDeleter() (BatchDeleter, bool) }
	NativeFileFSProvider     interface{ AsNativeFileFS() (NativeFileFS, bool) }
	PostPolicySignerProvider interface {
		AsPostPolicySigner() (PostPolicySigner, bool)
	}
	TaggerProvider interface{ AsTagger() (Tagger, bool) }
)

// AsMultipartUploader 探测驱动（或其装饰器）是否支持分片上传能力。
func AsMultipartUploader(fsys FS) (MultipartUploader, bool) {
	if fsys == nil {
		return nil, false
	}
	if v, ok := fsys.(MultipartUploader); ok {
		return v, true
	}
	if p, ok := fsys.(MultipartUploaderProvider); ok {
		return p.AsMultipartUploader()
	}
	return nil, false
}

// AsURLResolver 探测驱动（或其装饰器）是否支持 URL 解析能力。
func AsURLResolver(fsys FS) (URLResolver, bool) {
	if fsys == nil {
		return nil, false
	}
	if v, ok := fsys.(URLResolver); ok {
		return v, true
	}
	if p, ok := fsys.(URLResolverProvider); ok {
		return p.AsURLResolver()
	}
	return nil, false
}

// AsURLSigner 探测驱动（或其装饰器）是否支持预签名 URL 能力。
func AsURLSigner(fsys FS) (URLSigner, bool) {
	if fsys == nil {
		return nil, false
	}
	if v, ok := fsys.(URLSigner); ok {
		return v, true
	}
	if p, ok := fsys.(URLSignerProvider); ok {
		return p.AsURLSigner()
	}
	return nil, false
}

// AsMetadataUpdater 探测驱动（或其装饰器）是否支持用户元数据更新能力。
func AsMetadataUpdater(fsys FS) (MetadataUpdater, bool) {
	if fsys == nil {
		return nil, false
	}
	if v, ok := fsys.(MetadataUpdater); ok {
		return v, true
	}
	if p, ok := fsys.(MetadataUpdaterProvider); ok {
		return p.AsMetadataUpdater()
	}
	return nil, false
}

// AsBatchDeleter 探测驱动（或其装饰器）是否支持批量删除能力。
func AsBatchDeleter(fsys FS) (BatchDeleter, bool) {
	if fsys == nil {
		return nil, false
	}
	if v, ok := fsys.(BatchDeleter); ok {
		return v, true
	}
	if p, ok := fsys.(BatchDeleterProvider); ok {
		return p.AsBatchDeleter()
	}
	return nil, false
}

// AsNativeFileFS 探测驱动（或其装饰器）是否支持原生文件句柄能力。
func AsNativeFileFS(fsys FS) (NativeFileFS, bool) {
	if fsys == nil {
		return nil, false
	}
	if v, ok := fsys.(NativeFileFS); ok {
		return v, true
	}
	if p, ok := fsys.(NativeFileFSProvider); ok {
		return p.AsNativeFileFS()
	}
	return nil, false
}

// AsPostPolicySigner 探测驱动（或其装饰器）是否支持客户端表单直传策略签名能力。
func AsPostPolicySigner(fsys FS) (PostPolicySigner, bool) {
	if fsys == nil {
		return nil, false
	}
	if v, ok := fsys.(PostPolicySigner); ok {
		return v, true
	}
	if p, ok := fsys.(PostPolicySignerProvider); ok {
		return p.AsPostPolicySigner()
	}
	return nil, false
}

// AsTagger 探测驱动（或其装饰器）是否支持对象标签读写能力。
func AsTagger(fsys FS) (Tagger, bool) {
	if fsys == nil {
		return nil, false
	}
	if v, ok := fsys.(Tagger); ok {
		return v, true
	}
	if p, ok := fsys.(TaggerProvider); ok {
		return p.AsTagger()
	}
	return nil, false
}

// InferContentType 推断对象的 Content-Type：优先使用显式值，其次按扩展名推断，
// 均为空时回退为 "application/octet-stream"。
func InferContentType(filePath, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if ct := TypeByExtension(filePath); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

// SliceRange 依据总大小 size 校验并计算 ByteRange 的实际起始偏移和长度：
//   - r == nil 返回 (0, size, nil)
//   - Offset < 0 或 Offset > size 返回 ErrInvalidRange
//   - Offset == size 返回 (size, 0, nil)
//   - Length < 0 读取到末尾；Length 超出末尾时截断到末尾
func SliceRange(size int64, r *ByteRange) (offset, length int64, err error) {
	if r == nil {
		return 0, size, nil
	}
	if r.Offset < 0 || r.Offset > size {
		return 0, 0, ErrInvalidRange
	}
	if r.Offset == size || r.Length == 0 {
		return r.Offset, 0, nil
	}
	remaining := size - r.Offset
	if r.Length < 0 || r.Length > remaining {
		return r.Offset, remaining, nil
	}
	return r.Offset, r.Length, nil
}
