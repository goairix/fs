package local

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/goairix/fs"
)

// localFs 本地文件系统
type localFs struct {
	rootPath         string
	subPath          string
	multipartStorage MultipartStorage
	mu               sync.Mutex
}

type Config struct {
	RootPath         string // 根目录路径
	SubPath          string // 子目录路径
	MultipartStorage MultipartStorage
}

func New(conf Config) (fs.FileSystem, error) {
	root := filepath.Clean(conf.RootPath)
	if sub := strings.Trim(conf.SubPath, "/"); sub != "" {
		base := filepath.Join(root, filepath.FromSlash(sub))
		rel, err := filepath.Rel(root, base)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("local: subPath %q escapes root directory", conf.SubPath)
		}
	}
	if conf.MultipartStorage == nil {
		storage, err := NewFileMultipartStorage(filepath.Join(conf.RootPath, ".multipart"))
		if err != nil {
			return nil, err
		}
		conf.MultipartStorage = storage
	}
	return &localFs{
		rootPath:         conf.RootPath,
		subPath:          conf.SubPath,
		multipartStorage: conf.MultipartStorage,
	}, nil
}

func (driver *localFs) List(_ context.Context, path string, opts ...fs.Option) ([]fs.FileInfo, error) {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(fullPath)
	if err != nil {
		return nil, err
	}

	var files []fs.FileInfo
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, info)
	}
	return files, nil
}

func (driver *localFs) MakeDir(_ context.Context, path string, perm os.FileMode, opts ...fs.Option) error {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return err
	}
	return os.MkdirAll(fullPath, perm)
}

func (driver *localFs) RemoveDir(_ context.Context, path string, opts ...fs.Option) error {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return err
	}
	return os.RemoveAll(fullPath)
}

func (driver *localFs) CopyDir(ctx context.Context, src, dst string, opts ...fs.Option) error {
	srcPath, err := driver.resolvePath(src)
	if err != nil {
		return err
	}
	dstPath, err := driver.resolvePath(dst)
	if err != nil {
		return err
	}
	return filepath.Walk(srcPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcPath, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dstPath, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		return driver.Copy(ctx, filepath.Join(src, rel), filepath.Join(dst, rel), opts...)
	})
}

func (driver *localFs) MoveDir(ctx context.Context, src, dst string, opts ...fs.Option) error {
	srcPath, err := driver.resolvePath(src)
	if err != nil {
		return err
	}
	if err := driver.CopyDir(ctx, src, dst, opts...); err != nil {
		return err
	}
	return os.RemoveAll(srcPath)
}

func (driver *localFs) RenameDir(ctx context.Context, oldPath, newPath string, opts ...fs.Option) error {
	return driver.MoveDir(ctx, oldPath, newPath, opts...)
}

func (driver *localFs) Create(ctx context.Context, path string, opts ...fs.Option) (io.WriteCloser, error) {
	options := &fs.Options{}
	for _, opt := range opts {
		opt(options)
	}

	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return nil, err
	}

	file, err := os.Create(fullPath)
	if err != nil {
		return nil, err
	}

	// 本地文件系统不处理 ContentType，只处理 Metadata
	if options.Metadata != nil {
		if err = driver.SetMetadata(ctx, path, options.Metadata); err != nil {
			_ = file.Close()
			return nil, err
		}
	}

	return file, nil
}

func (driver *localFs) Open(_ context.Context, path string, opts ...fs.Option) (io.ReadCloser, error) {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return os.Open(fullPath)
}

func (driver *localFs) OpenFile(_ context.Context, path string, flag int, perm os.FileMode, opts ...fs.Option) (io.ReadWriteCloser, error) {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return os.OpenFile(fullPath, flag, perm)
}

func (driver *localFs) Remove(_ context.Context, path string, opts ...fs.Option) error {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return err
	}
	return os.Remove(fullPath)
}

func (driver *localFs) Copy(ctx context.Context, src, dst string, opts ...fs.Option) error {
	sourceFile, err := driver.Open(ctx, src)
	if err != nil {
		return err
	}
	defer func() {
		_ = sourceFile.Close()
	}()

	destFile, err := driver.Create(ctx, dst)
	if err != nil {
		return err
	}
	defer func() {
		_ = destFile.Close()
	}()

	_, err = io.Copy(destFile, sourceFile)
	return err
}

func (driver *localFs) Move(_ context.Context, src, dst string, opts ...fs.Option) error {
	srcPath, err := driver.resolvePath(src)
	if err != nil {
		return err
	}
	dstPath, err := driver.resolvePath(dst)
	if err != nil {
		return err
	}
	return os.Rename(srcPath, dstPath)
}

func (driver *localFs) Rename(_ context.Context, oldPath, newPath string, opts ...fs.Option) error {
	oldFull, err := driver.resolvePath(oldPath)
	if err != nil {
		return err
	}
	newFull, err := driver.resolvePath(newPath)
	if err != nil {
		return err
	}
	return os.Rename(oldFull, newFull)
}

func (driver *localFs) Stat(_ context.Context, path string, opts ...fs.Option) (fs.FileInfo, error) {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return os.Stat(fullPath)
}

func (driver *localFs) GetMimeType(_ context.Context, path string, opts ...fs.Option) (string, error) {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return "", err
	}
	file, err := os.Open(fullPath)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = file.Close()
	}()

	// 读取文件前512字节用于检测文件类型
	buffer := make([]byte, 512)
	n, err := file.Read(buffer)
	if err != nil && err != io.EOF {
		return "", err
	}

	// 使用 http.DetectContentType 检测 MIME 类型
	return http.DetectContentType(buffer[:n]), nil
}

func (driver *localFs) SetMetadata(_ context.Context, path string, metadata map[string]any, opts ...fs.Option) error {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return err
	}
	// 本地文件系统只支持修改文件权限和时间戳
	if mode, ok := metadata["mode"]; ok {
		if m, ok := mode.(os.FileMode); ok {
			if err := os.Chmod(fullPath, m); err != nil {
				return err
			}
		}
	}
	return nil
}

func (driver *localFs) GetMetadata(_ context.Context, path string, opts ...fs.Option) (map[string]any, error) {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		return nil, err
	}

	return map[string]interface{}{
		"name":        info.Name(),
		"size":        info.Size(),
		"mode":        info.Mode(),
		"modify_time": info.ModTime(),
		"is_dir":      info.IsDir(),
	}, nil
}

func (driver *localFs) Exists(_ context.Context, path string, opts ...fs.Option) (bool, error) {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(fullPath)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func (driver *localFs) IsDir(_ context.Context, path string, opts ...fs.Option) (bool, error) {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return info.IsDir(), nil
}

func (driver *localFs) IsFile(_ context.Context, path string, opts ...fs.Option) (bool, error) {
	fullPath, err := driver.resolvePath(path)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return !info.IsDir(), nil
}

// basePath 返回当前驱动允许访问的根目录（包含 SubPath）
func (driver *localFs) basePath() string {
	base := filepath.Clean(driver.rootPath)
	if sub := strings.Trim(driver.subPath, "/"); sub != "" {
		base = filepath.Join(base, filepath.FromSlash(sub))
	}
	return base
}

// resolvePath 解析并校验目标路径，防止路径穿越逃逸出根目录
func (driver *localFs) resolvePath(path string) (string, error) {
	base := driver.basePath()
	cleaned := filepath.FromSlash(strings.TrimLeft(path, "/"))
	target := filepath.Join(base, cleaned)
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("local: path %q escapes root directory", path)
	}
	return target, nil
}

func (driver *localFs) path(path string) string {
	if driver.subPath != "" {
		return strings.Trim(driver.subPath, "/") + "/" + strings.TrimLeft(path, "/")
	}
	return strings.TrimLeft(path, "/")
}
