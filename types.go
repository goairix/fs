package fs

import (
	"fmt"
	iofs "io/fs"
	"strings"
	"time"
)

// AccessMode 访问模式。
type AccessMode uint8

const (
	Private    AccessMode = iota // 私有读写
	PublicRead                   // 公共读
)

// Metadata 用户自定义对象元数据（key 统一小写，value 仅允许可打印 ASCII）。
type Metadata map[string]string

// ValidateMetadata 校验并规范化元数据：key 统一转小写且仅允许 [a-z0-9-]，
// value 仅允许可打印 ASCII（0x20-0x7E）。输入为 nil 时返回 (nil, nil)。
func ValidateMetadata(m Metadata) (Metadata, error) {
	if m == nil {
		return nil, nil
	}
	out := make(Metadata, len(m))
	for k, v := range m {
		lower := strings.ToLower(k)
		if lower == "" {
			return nil, fmt.Errorf("empty metadata key: %w", ErrInvalidArgument)
		}
		for i := 0; i < len(lower); i++ {
			c := lower[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return nil, fmt.Errorf("invalid metadata key %q: %w", k, ErrInvalidArgument)
			}
		}
		for i := 0; i < len(v); i++ {
			c := v[i]
			if c < 0x20 || c > 0x7E {
				return nil, fmt.Errorf("invalid non-ASCII metadata value for key %q: %w", lower, ErrInvalidArgument)
			}
		}
		out[lower] = v
	}
	return out, nil
}

// ByteRange 描述按字节范围读取的区间。
type ByteRange struct {
	Offset int64 // 起始偏移（>= 0）
	Length int64 // 读取字节数（< 0 表示直到末尾；0 表示空流）
}

// ObjectInfo 描述文件或目录的统一元信息。
type ObjectInfo struct {
	Path        string        // 逻辑路径（不含 SubPath，无首尾斜杠）
	Name        string        // 基础名（path.Base(Path)）
	Size        int64         // 文件字节数（目录为 0）
	ModTime     time.Time     // 最后修改时间（目录可为零值）
	IsDir       bool          // 是否为目录
	ContentType string        // MIME 类型（仅 Stat 保证填充）
	ETag        string        // 实体标签（去除首尾双引号）
	Mode        iofs.FileMode // 文件权限（对象存储文件默认 0644，目录默认 ModeDir|0755）
	Metadata    Metadata      // 用户自定义元数据（仅 Stat 保证填充）
}

// ListResult 表示一次分页目录列表的结果。
type ListResult struct {
	Items      []ObjectInfo
	NextCursor string // 不透明游标，供下一次 List 使用
	HasMore    bool   // 判断是否还有下一页的唯一依据
}

// MultipartPart 描述单个已上传分片。
type MultipartPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
	Size       int64  `json:"size"`
}

// MultipartUpload 描述一个未完成的分片上传任务。
type MultipartUpload struct {
	UploadID   string    `json:"upload_id"`
	Path       string    `json:"path"` // 逻辑路径（不含 SubPath）
	CreateTime time.Time `json:"create_time"`
}
