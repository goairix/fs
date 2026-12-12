package fs

import (
	"fmt"
	iofs "io/fs"
	"time"
)

// 默认与上限常量。
const (
	DefaultListLimit   = 1000
	MaxListLimit       = 1000
	DefaultConcurrency = 4
	DefaultSignExpires = 15 * time.Minute
	MaxSignExpires     = 7 * 24 * time.Hour
	MinPartSize        = 5 << 20 // 5 MiB（S3/OSS/COS/OBS 最小分片大小）
	DefaultPartSize    = 8 << 20 // 8 MiB
	MaxMultipartParts  = 10000   // 对象存储通用最大分片数
)

// PutOptions 写入操作解析后的选项。
type PutOptions struct {
	ContentType        string
	ContentDisposition string
	CacheControl       string
	Metadata           Metadata
	ContentLength      int64 // < 0 表示未指定
	FileMode           iofs.FileMode
	StorageClass       StorageClass
}

// GetOptions 读取操作解析后的选项。
type GetOptions struct {
	Range *ByteRange
}

// ListOptions 列表操作解析后的选项。
type ListOptions struct {
	Cursor    string
	Limit     int
	Recursive bool
}

// DirOptions 目录批量操作（CopyDir/MoveDir/DeleteDir）解析后的选项。
type DirOptions struct {
	Concurrency int
}

// URLOptions URL 生成与签名操作解析后的选项。
type URLOptions struct {
	Expires            time.Duration
	CDNDomain          string
	ContentType        string
	ContentDisposition string
}

// MultipartInitOptions 分片初始化解析后的选项。
type MultipartInitOptions struct {
	ContentType        string
	ContentDisposition string
	CacheControl       string
	Metadata           Metadata
	StorageClass       StorageClass
}

// MultipartListOptions 未完成分片列表解析后的选项。
type MultipartListOptions struct {
	Prefix string
}

// MetadataOptions 元数据更新解析后的选项。
type MetadataOptions struct {
	ContentType        string
	ContentDisposition string
	CacheControl       string
}

// UploadOptions 通用流式上传器解析后的选项。
type UploadOptions struct {
	PutOptions
	PartSize    int64
	Concurrency int
	Progress    ProgressFunc
}

// CopyBetweenOptions 跨驱动流式迁移解析后的选项。
type CopyBetweenOptions struct {
	UploadOptions
	Overwrite        bool
	PreserveMetadata bool
}

// DownloadOptions 并发分片下载解析后的选项。
type DownloadOptions struct {
	PartSize    int64
	Concurrency int
	Resume      bool
	Progress    ProgressFunc
}

// PostPolicyOptions 客户端表单直传策略签名解析后的选项。
type PostPolicyOptions struct {
	Expires           time.Duration
	ContentLengthMin  int64
	ContentLengthMax  int64
	HasContentLength  bool
	ContentType       string
	ContentTypePrefix string
	Metadata          Metadata
	CDNDomain         string
}

// 操作级 Option 接口。
type (
	PutOption           interface{ applyPut(*PutOptions) }
	GetOption           interface{ applyGet(*GetOptions) }
	ListOption          interface{ applyList(*ListOptions) }
	DirOption           interface{ applyDir(*DirOptions) }
	URLOption           interface{ applyURL(*URLOptions) }
	MultipartInitOption interface{ applyMultipartInit(*MultipartInitOptions) }
	MultipartListOption interface{ applyMultipartList(*MultipartListOptions) }
	MetadataOption      interface{ applyMetadata(*MetadataOptions) }
	UploadOption        interface{ applyUpload(*UploadOptions) }
	CopyBetweenOption   interface{ applyCopyBetween(*CopyBetweenOptions) }
	DownloadOption      interface{ applyDownload(*DownloadOptions) }
	PostPolicyOption    interface{ applyPostPolicy(*PostPolicyOptions) }
)

// ContentTypeOption 设置对象的 Content-Type。
type ContentTypeOption string

func (o ContentTypeOption) applyPut(opts *PutOptions) { opts.ContentType = string(o) }
func (o ContentTypeOption) applyMultipartInit(opts *MultipartInitOptions) {
	opts.ContentType = string(o)
}
func (o ContentTypeOption) applyMetadata(opts *MetadataOptions)     { opts.ContentType = string(o) }
func (o ContentTypeOption) applyURL(opts *URLOptions)               { opts.ContentType = string(o) }
func (o ContentTypeOption) applyUpload(opts *UploadOptions)         { opts.ContentType = string(o) }
func (o ContentTypeOption) applyPostPolicy(opts *PostPolicyOptions) { opts.ContentType = string(o) }

// WithContentType 设置对象 Content-Type。
func WithContentType(v string) ContentTypeOption { return ContentTypeOption(v) }

// ContentDispositionOption 设置对象的 Content-Disposition。
type ContentDispositionOption string

func (o ContentDispositionOption) applyPut(opts *PutOptions) { opts.ContentDisposition = string(o) }
func (o ContentDispositionOption) applyMultipartInit(opts *MultipartInitOptions) {
	opts.ContentDisposition = string(o)
}
func (o ContentDispositionOption) applyMetadata(opts *MetadataOptions) {
	opts.ContentDisposition = string(o)
}
func (o ContentDispositionOption) applyURL(opts *URLOptions) { opts.ContentDisposition = string(o) }
func (o ContentDispositionOption) applyUpload(opts *UploadOptions) {
	opts.ContentDisposition = string(o)
}

// WithContentDisposition 设置对象 Content-Disposition。
func WithContentDisposition(v string) ContentDispositionOption { return ContentDispositionOption(v) }

// CacheControlOption 设置对象的 Cache-Control。
type CacheControlOption string

func (o CacheControlOption) applyPut(opts *PutOptions) { opts.CacheControl = string(o) }
func (o CacheControlOption) applyMultipartInit(opts *MultipartInitOptions) {
	opts.CacheControl = string(o)
}
func (o CacheControlOption) applyMetadata(opts *MetadataOptions) { opts.CacheControl = string(o) }
func (o CacheControlOption) applyUpload(opts *UploadOptions)     { opts.CacheControl = string(o) }

// WithCacheControl 设置对象 Cache-Control。
func WithCacheControl(v string) CacheControlOption { return CacheControlOption(v) }

// MetadataOptionValue 设置用户自定义元数据。
type MetadataOptionValue struct{ m Metadata }

func (o MetadataOptionValue) applyPut(opts *PutOptions)                     { opts.Metadata = o.m }
func (o MetadataOptionValue) applyMultipartInit(opts *MultipartInitOptions) { opts.Metadata = o.m }
func (o MetadataOptionValue) applyUpload(opts *UploadOptions)               { opts.Metadata = o.m }
func (o MetadataOptionValue) applyPostPolicy(opts *PostPolicyOptions)       { opts.Metadata = o.m }

// WithMetadata 设置用户自定义元数据。
func WithMetadata(m Metadata) MetadataOptionValue { return MetadataOptionValue{m: m} }

// ContentLengthOption 指定写入流的已知字节长度。
type ContentLengthOption int64

func (o ContentLengthOption) applyPut(opts *PutOptions)       { opts.ContentLength = int64(o) }
func (o ContentLengthOption) applyUpload(opts *UploadOptions) { opts.ContentLength = int64(o) }

// WithContentLength 指定流的已知字节长度，避免缓冲。
func WithContentLength(n int64) ContentLengthOption { return ContentLengthOption(n) }

// FileModeOption 指定本地文件权限。
type FileModeOption iofs.FileMode

func (o FileModeOption) applyPut(opts *PutOptions)       { opts.FileMode = iofs.FileMode(o) }
func (o FileModeOption) applyUpload(opts *UploadOptions) { opts.FileMode = iofs.FileMode(o) }

// WithFileMode 指定文件权限（仅本地驱动生效）。
func WithFileMode(mode iofs.FileMode) FileModeOption { return FileModeOption(mode) }

// RangeOption 指定字节读取范围。
type RangeOption struct{ r ByteRange }

func (o RangeOption) applyGet(opts *GetOptions) {
	r := o.r
	opts.Range = &r
}

// WithRange 指定读取范围；length < 0 表示读取到文件末尾。
func WithRange(offset, length int64) RangeOption {
	return RangeOption{r: ByteRange{Offset: offset, Length: length}}
}

// CursorOption 指定列表分页游标。
type CursorOption string

func (o CursorOption) applyList(opts *ListOptions) { opts.Cursor = string(o) }

// WithCursor 指定分页游标。
func WithCursor(cursor string) CursorOption { return CursorOption(cursor) }

// LimitOption 指定列表单页上限。
type LimitOption int

func (o LimitOption) applyList(opts *ListOptions) { opts.Limit = int(o) }

// WithLimit 指定单页返回上限（最大 1000）。
func WithLimit(limit int) LimitOption { return LimitOption(limit) }

// RecursiveOption 指定列表是否递归。
type RecursiveOption bool

func (o RecursiveOption) applyList(opts *ListOptions) { opts.Recursive = bool(o) }

// WithRecursive 指定是否递归列出所有文件。
func WithRecursive(recursive bool) RecursiveOption { return RecursiveOption(recursive) }

// ConcurrencyOption 指定目录操作并发度。
type ConcurrencyOption int

func (o ConcurrencyOption) applyDir(opts *DirOptions) { opts.Concurrency = int(o) }

// WithConcurrency 指定目录批量操作的并发度。
func WithConcurrency(n int) ConcurrencyOption { return ConcurrencyOption(n) }

// ExpiresOption 指定预签名 URL 有效期。
type ExpiresOption time.Duration

func (o ExpiresOption) applyURL(opts *URLOptions) { opts.Expires = time.Duration(o) }
func (o ExpiresOption) applyPostPolicy(opts *PostPolicyOptions) {
	opts.Expires = time.Duration(o)
}

// WithExpires 指定预签名 URL 有效期（默认 15 分钟，上限 7 天）。
func WithExpires(d time.Duration) ExpiresOption { return ExpiresOption(d) }

// CDNDomainOption 指定 CDN 域名。
type CDNDomainOption string

func (o CDNDomainOption) applyURL(opts *URLOptions)               { opts.CDNDomain = string(o) }
func (o CDNDomainOption) applyPostPolicy(opts *PostPolicyOptions) { opts.CDNDomain = string(o) }

// WithCDNDomain 指定替换的 CDN 域名（含协议，如 https://cdn.example.com）。
func WithCDNDomain(domain string) CDNDomainOption { return CDNDomainOption(domain) }

// PrefixOption 指定未完成分片列表的逻辑路径前缀。
type PrefixOption string

func (o PrefixOption) applyMultipartList(opts *MultipartListOptions) { opts.Prefix = string(o) }

// WithPrefix 指定未完成分片列表的逻辑路径前缀。
func WithPrefix(prefix string) PrefixOption { return PrefixOption(prefix) }

// PartSizeOption 指定通用上传器的分片大小。
type PartSizeOption int64

func (o PartSizeOption) applyUpload(opts *UploadOptions)           { opts.PartSize = int64(o) }
func (o PartSizeOption) applyCopyBetween(opts *CopyBetweenOptions) { opts.PartSize = int64(o) }
func (o PartSizeOption) applyDownload(opts *DownloadOptions)       { opts.PartSize = int64(o) }

// WithPartSize 指定分片大小（上传默认 8 MiB 且不小于 5 MiB；下载默认 8 MiB 且允许小于 5 MiB）。
func WithPartSize(n int64) PartSizeOption { return PartSizeOption(n) }

// UploadConcurrencyOption 指定通用上传器的并发上传数。
type UploadConcurrencyOption int

func (o UploadConcurrencyOption) applyUpload(opts *UploadOptions) { opts.Concurrency = int(o) }
func (o UploadConcurrencyOption) applyCopyBetween(opts *CopyBetweenOptions) {
	opts.Concurrency = int(o)
}

// WithUploadConcurrency 指定并发分片上传数（默认 4）。
func WithUploadConcurrency(n int) UploadConcurrencyOption { return UploadConcurrencyOption(n) }

// ProgressOption 指定流式传输进度回调。
type ProgressOption struct{ fn ProgressFunc }

func (o ProgressOption) applyUpload(opts *UploadOptions)           { opts.Progress = o.fn }
func (o ProgressOption) applyCopyBetween(opts *CopyBetweenOptions) { opts.Progress = o.fn }
func (o ProgressOption) applyDownload(opts *DownloadOptions)       { opts.Progress = o.fn }

// WithProgress 为流式传输注册进度回调。
func WithProgress(fn ProgressFunc) ProgressOption { return ProgressOption{fn: fn} }

// OverwriteOption 指定目标已存在时是否允许覆盖。
type OverwriteOption bool

func (o OverwriteOption) applyCopyBetween(opts *CopyBetweenOptions) { opts.Overwrite = bool(o) }

// WithOverwrite 指定跨驱动复制时目标已存在是否覆盖（默认 true；false 时返回 ErrAlreadyExists，非原子检查）。
func WithOverwrite(overwrite bool) OverwriteOption { return OverwriteOption(overwrite) }

// PreserveMetadataOption 指定是否透传源对象的 ContentType 与 Metadata。
type PreserveMetadataOption bool

func (o PreserveMetadataOption) applyCopyBetween(opts *CopyBetweenOptions) {
	opts.PreserveMetadata = bool(o)
}

// WithPreserveMetadata 指定跨驱动复制时是否透传 ObjectInfo 中的 ContentType 与 Metadata（默认 true）。
func WithPreserveMetadata(preserve bool) PreserveMetadataOption {
	return PreserveMetadataOption(preserve)
}

// DownloadConcurrencyOption 指定并发分片下载的并发数。
type DownloadConcurrencyOption int

func (o DownloadConcurrencyOption) applyDownload(opts *DownloadOptions) { opts.Concurrency = int(o) }

// WithDownloadConcurrency 指定并发分片下载数（默认 4）。
func WithDownloadConcurrency(n int) DownloadConcurrencyOption { return DownloadConcurrencyOption(n) }

// ResumeOption 指定 DownloadToFile 是否启用本地断点续传。
type ResumeOption bool

func (o ResumeOption) applyDownload(opts *DownloadOptions) { opts.Resume = bool(o) }

// WithResume 指定 DownloadToFile 是否启用基于 ETag/Size 校验的断点续传（默认 false）。
func WithResume(enable bool) ResumeOption { return ResumeOption(enable) }

// StorageClassOption 指定对象存储类型。
type StorageClassOption StorageClass

func (o StorageClassOption) applyPut(opts *PutOptions) { opts.StorageClass = StorageClass(o) }
func (o StorageClassOption) applyMultipartInit(opts *MultipartInitOptions) {
	opts.StorageClass = StorageClass(o)
}
func (o StorageClassOption) applyUpload(opts *UploadOptions) { opts.StorageClass = StorageClass(o) }
func (o StorageClassOption) applyCopyBetween(opts *CopyBetweenOptions) {
	opts.StorageClass = StorageClass(o)
}

// WithStorageClass 指定对象存储类型（可使用 StorageStandard 等枚举或厂商原生字符串）。
func WithStorageClass(sc StorageClass) StorageClassOption { return StorageClassOption(sc) }

// ContentLengthRangeOption 限制表单直传允许的文件字节数区间 [min, max]。
type ContentLengthRangeOption struct {
	min int64
	max int64
}

func (o ContentLengthRangeOption) applyPostPolicy(opts *PostPolicyOptions) {
	opts.ContentLengthMin = o.min
	opts.ContentLengthMax = o.max
	opts.HasContentLength = true
}

// WithContentLengthRange 限制客户端表单直传文件大小范围 [min, max]。
func WithContentLengthRange(minBytes, maxBytes int64) ContentLengthRangeOption {
	return ContentLengthRangeOption{min: minBytes, max: maxBytes}
}

// ContentTypePrefixOption 限制表单直传允许的 Content-Type 前缀（如 "image/"）。
type ContentTypePrefixOption string

func (o ContentTypePrefixOption) applyPostPolicy(opts *PostPolicyOptions) {
	opts.ContentTypePrefix = string(o)
}

// WithContentTypePrefix 限制客户端表单直传 Content-Type 前缀（与 WithContentType 互斥）。
func WithContentTypePrefix(prefix string) ContentTypePrefixOption {
	return ContentTypePrefixOption(prefix)
}

// ApplyPutOptions 解析 PutOption 列表。
func ApplyPutOptions(opts ...PutOption) PutOptions {
	res := PutOptions{ContentLength: -1}
	for _, opt := range opts {
		if opt != nil {
			opt.applyPut(&res)
		}
	}
	return res
}

// ApplyGetOptions 解析 GetOption 列表。
func ApplyGetOptions(opts ...GetOption) GetOptions {
	var res GetOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyGet(&res)
		}
	}
	return res
}

// ApplyListOptions 解析 ListOption 列表。
func ApplyListOptions(opts ...ListOption) ListOptions {
	res := ListOptions{Limit: DefaultListLimit}
	for _, opt := range opts {
		if opt != nil {
			opt.applyList(&res)
		}
	}
	if res.Limit <= 0 {
		res.Limit = DefaultListLimit
	} else if res.Limit > MaxListLimit {
		res.Limit = MaxListLimit
	}
	return res
}

// ApplyDirOptions 解析 DirOption 列表。
func ApplyDirOptions(opts ...DirOption) DirOptions {
	res := DirOptions{Concurrency: DefaultConcurrency}
	for _, opt := range opts {
		if opt != nil {
			opt.applyDir(&res)
		}
	}
	if res.Concurrency <= 0 {
		res.Concurrency = DefaultConcurrency
	}
	return res
}

// ApplyURLOptions 解析 URLOption 列表。
func ApplyURLOptions(opts ...URLOption) URLOptions {
	res := URLOptions{Expires: DefaultSignExpires}
	for _, opt := range opts {
		if opt != nil {
			opt.applyURL(&res)
		}
	}
	if res.Expires <= 0 {
		res.Expires = DefaultSignExpires
	} else if res.Expires > MaxSignExpires {
		res.Expires = MaxSignExpires
	}
	return res
}

// ApplyMultipartInitOptions 解析 MultipartInitOption 列表。
func ApplyMultipartInitOptions(opts ...MultipartInitOption) MultipartInitOptions {
	var res MultipartInitOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyMultipartInit(&res)
		}
	}
	return res
}

// ApplyMultipartListOptions 解析 MultipartListOption 列表。
func ApplyMultipartListOptions(opts ...MultipartListOption) MultipartListOptions {
	var res MultipartListOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyMultipartList(&res)
		}
	}
	return res
}

// ApplyMetadataOptions 解析 MetadataOption 列表。
func ApplyMetadataOptions(opts ...MetadataOption) MetadataOptions {
	var res MetadataOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyMetadata(&res)
		}
	}
	return res
}

// ApplyUploadOptions 解析 UploadOption 列表。
func ApplyUploadOptions(opts ...UploadOption) UploadOptions {
	res := UploadOptions{
		PutOptions:  PutOptions{ContentLength: -1},
		PartSize:    DefaultPartSize,
		Concurrency: DefaultConcurrency,
	}
	for _, opt := range opts {
		if opt != nil {
			opt.applyUpload(&res)
		}
	}
	if res.PartSize < MinPartSize {
		res.PartSize = MinPartSize
	}
	if res.Concurrency <= 0 {
		res.Concurrency = DefaultConcurrency
	}
	return res
}

// ApplyCopyBetweenOptions 解析 CopyBetweenOption 列表。
func ApplyCopyBetweenOptions(opts ...CopyBetweenOption) CopyBetweenOptions {
	res := CopyBetweenOptions{
		UploadOptions: UploadOptions{
			PutOptions:  PutOptions{ContentLength: -1},
			PartSize:    DefaultPartSize,
			Concurrency: DefaultConcurrency,
		},
		Overwrite:        true,
		PreserveMetadata: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt.applyCopyBetween(&res)
		}
	}
	if res.PartSize < MinPartSize {
		res.PartSize = MinPartSize
	}
	if res.Concurrency <= 0 {
		res.Concurrency = DefaultConcurrency
	}
	return res
}

// ApplyDownloadOptions 解析 DownloadOption 列表。
// 下载分片大小默认 8 MiB（<= 0 回退默认），不套用上传的 5 MiB MinPartSize 下限。
func ApplyDownloadOptions(opts ...DownloadOption) DownloadOptions {
	res := DownloadOptions{
		PartSize:    DefaultPartSize,
		Concurrency: DefaultConcurrency,
	}
	for _, opt := range opts {
		if opt != nil {
			opt.applyDownload(&res)
		}
	}
	if res.PartSize <= 0 {
		res.PartSize = DefaultPartSize
	}
	if res.Concurrency <= 0 {
		res.Concurrency = DefaultConcurrency
	}
	return res
}

// ApplyPostPolicyOptions 解析 PostPolicyOption 列表。
func ApplyPostPolicyOptions(opts ...PostPolicyOption) PostPolicyOptions {
	res := PostPolicyOptions{Expires: DefaultSignExpires}
	for _, opt := range opts {
		if opt != nil {
			opt.applyPostPolicy(&res)
		}
	}
	if res.Expires <= 0 {
		res.Expires = DefaultSignExpires
	} else if res.Expires > MaxSignExpires {
		res.Expires = MaxSignExpires
	}
	return res
}

// ValidatePostPolicyOptions 校验 PostPolicyOptions 合法性并规范化 Metadata。
func ValidatePostPolicyOptions(o PostPolicyOptions) (Metadata, error) {
	if o.HasContentLength && (o.ContentLengthMin < 0 || o.ContentLengthMax < 0 || o.ContentLengthMin > o.ContentLengthMax) {
		return nil, fmt.Errorf("invalid content length range [%d, %d]: %w", o.ContentLengthMin, o.ContentLengthMax, ErrInvalidArgument)
	}
	if o.ContentType != "" && o.ContentTypePrefix != "" {
		return nil, fmt.Errorf("WithContentType and WithContentTypePrefix are mutually exclusive: %w", ErrInvalidArgument)
	}
	return ValidateMetadata(o.Metadata)
}
