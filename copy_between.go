package fs

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// lengthVerifiedReader 校验从源流读取的实际字节数与 Stat 声明的期望长度一致。
// 注意：提前 EOF 时不得直接返回 io.ErrUnexpectedEOF，因为 Upload 内部通过 io.ReadFull
// 判断分片尾片时会把 io.ErrUnexpectedEOF 视为正常结束；返回独立错误可确保 Upload 触发 AbortMultipart。
type lengthVerifiedReader struct {
	r        io.Reader
	path     string
	expected int64
	read     int64
}

func (l *lengthVerifiedReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if n > 0 {
		l.read += int64(n)
		if l.read > l.expected {
			return 0, WrapPathError("copy_between", l.path,
				fmt.Errorf("source stream exceeded expected size %d: %w", l.expected, ErrInvalidArgument))
		}
	}
	if errors.Is(err, io.EOF) && l.read < l.expected {
		return n, WrapPathError("copy_between", l.path,
			fmt.Errorf("source stream truncated: read %d of %d bytes: %w", l.read, l.expected, ErrInvalidArgument))
	}
	return n, err
}

// CopyBetween 将 srcFS/srcPath 流式复制到 dstFS/dstPath，经由 fs.Upload 自动适配单片直传或并发分片上传。
//   - 不做 srcFS == dstFS 接口比较（同驱动拷贝请直接调用 fsys.Copy）；
//   - WithOverwrite(false) 采用先 Exists 再写入的非原子检查；
//   - 源流提前截断或超出 Stat 声明长度时会报错并中止目标分片上传，防止静默产出不完整文件；
//   - WithPreserveMetadata(true)（默认）会透传源 ObjectInfo 的 ContentType 与 Metadata（目标驱动不支持元数据时由目标决定）。
func CopyBetween(ctx context.Context, srcFS FS, srcPath string, dstFS FS, dstPath string, opts ...CopyBetweenOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if srcFS == nil || dstFS == nil {
		return fmt.Errorf("fs: nil FS in CopyBetween: %w", ErrInvalidArgument)
	}
	cleanSrc, err := CleanPath(srcPath)
	if err != nil || cleanSrc == "" {
		return WrapPathError("copy_between", srcPath, ErrInvalidPath)
	}
	cleanDst, err := CleanPath(dstPath)
	if err != nil || cleanDst == "" {
		return WrapPathError("copy_between", dstPath, ErrInvalidPath)
	}

	o := ApplyCopyBetweenOptions(opts...)

	if !o.Overwrite {
		exists, eerr := dstFS.Exists(ctx, cleanDst)
		if eerr != nil {
			return eerr
		}
		if exists {
			return WrapPathError("copy_between", dstPath, ErrAlreadyExists)
		}
	}

	info, err := srcFS.Stat(ctx, cleanSrc)
	if err != nil {
		return err
	}
	if info == nil {
		return WrapPathError("copy_between", srcPath, ErrNotFound)
	}
	if info.IsDir {
		return WrapPathError("copy_between", srcPath, ErrIsDir)
	}

	rc, err := srcFS.Get(ctx, cleanSrc)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	upOpts := []UploadOption{
		WithPartSize(o.PartSize),
		WithUploadConcurrency(o.Concurrency),
		WithContentLength(info.Size),
	}
	if o.Progress != nil {
		upOpts = append(upOpts, WithProgress(o.Progress))
	}
	if o.StorageClass != "" {
		upOpts = append(upOpts, WithStorageClass(o.StorageClass))
	}
	if o.PreserveMetadata {
		if info.ContentType != "" {
			upOpts = append(upOpts, WithContentType(info.ContentType))
		}
		if len(info.Metadata) > 0 {
			upOpts = append(upOpts, WithMetadata(info.Metadata))
		}
	}

	vr := &lengthVerifiedReader{
		r:        rc,
		path:     srcPath,
		expected: info.Size,
	}
	return Upload(ctx, dstFS, cleanDst, vr, upOpts...)
}
