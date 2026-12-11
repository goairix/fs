// Package local 提供基于 Go os.Root 沙箱的本地文件系统驱动实现（纯标准库，零第三方依赖）。
package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/goairix/fs/v2"
)

const (
	internalDir      = ".fs"
	internalTmpDir   = ".fs/tmp"
	internalPartsDir = ".fs/multipart/parts"
	internalStateDir = ".fs/multipart/state"
)

// Config 配置本地文件系统驱动。
type Config struct {
	RootPath         string           // 沙箱根目录（必填，不存在时自动创建）
	SubPath          string           // 可选子路径前缀（对外部调用方透明）
	TempDir          string           // 可选分片临时目录，默认 <RootPath>/.fs/multipart/parts
	MultipartStorage MultipartStorage // 可选分片状态存储器，默认本地文件实现
	BaseURL          string           // 可选访问基础 URL；非空时驱动同时实现 fs.URLResolver
	AccessMode       fs.AccessMode    // 访问模式
}

type localFS struct {
	mu      sync.Mutex
	closed  bool
	root    *os.Root
	scope   fs.PathScope
	tempDir string
	storage MultipartStorage
}

var (
	_ fs.FS                = (*localFS)(nil)
	_ fs.MultipartUploader = (*localFS)(nil)
	_ fs.BatchDeleter      = (*localFS)(nil)
	_ fs.NativeFileFS      = (*localFS)(nil)
)

// New 创建基于 os.Root 沙箱的本地文件系统驱动。
// 若配置了 BaseURL，返回实例同时实现 fs.URLResolver。
func New(cfg Config) (fs.FS, error) {
	if strings.TrimSpace(cfg.RootPath) == "" {
		return nil, fmt.Errorf("local: empty RootPath: %w", fs.ErrInvalidArgument)
	}
	scope, err := fs.NewPathScope(cfg.SubPath)
	if err != nil {
		return nil, err
	}
	if isReservedPath(scope.SubPath()) {
		return nil, fmt.Errorf("local: subPath %q cannot use reserved %q directory: %w", cfg.SubPath, internalDir, fs.ErrInvalidPath)
	}

	rootPath := filepath.Clean(cfg.RootPath)
	if err = os.MkdirAll(rootPath, 0755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	if err = root.MkdirAll(internalTmpDir, 0755); err != nil {
		_ = root.Close()
		return nil, err
	}

	tempDir := cfg.TempDir
	if tempDir == "" {
		tempDir = filepath.Join(rootPath, filepath.FromSlash(internalPartsDir))
	}
	storage := cfg.MultipartStorage
	if storage == nil {
		storage, err = NewFileMultipartStorage(filepath.Join(rootPath, filepath.FromSlash(internalStateDir)))
		if err != nil {
			_ = root.Close()
			return nil, err
		}
	}

	drv := &localFS{
		root:    root,
		scope:   scope,
		tempDir: tempDir,
		storage: storage,
	}

	if cfg.BaseURL != "" {
		parsed, perr := url.Parse(cfg.BaseURL)
		if perr != nil || parsed.Scheme == "" || parsed.Host == "" {
			_ = root.Close()
			return nil, fmt.Errorf("local: invalid BaseURL %q: %w", cfg.BaseURL, fs.ErrInvalidArgument)
		}
		return &localWithURL{
			localFS:  drv,
			baseURL:  strings.TrimRight(cfg.BaseURL, "/"),
			basePath: strings.Trim(parsed.Path, "/"),
		}, nil
	}
	return drv, nil
}

func isReservedPath(p string) bool {
	return p == internalDir || strings.HasPrefix(p, internalDir+"/")
}

func (d *localFS) checkOpen(op, p string) error {
	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	if closed {
		return fs.WrapPathError(op, p, iofs.ErrClosed)
	}
	return nil
}

func (d *localFS) resolveUserPath(op, p string, allowEmpty bool) (backendKey, logical string, err error) {
	cleaned, err := fs.CleanPath(p)
	if err != nil {
		return "", "", fs.WrapPathError(op, p, err)
	}
	if !allowEmpty && cleaned == "" {
		return "", "", fs.WrapPathError(op, p, fs.ErrInvalidPath)
	}
	if isReservedPath(cleaned) {
		return "", "", fs.WrapPathError(op, p, fs.ErrInvalidPath)
	}
	backendKey, err = d.scope.ToBackend(cleaned)
	if err != nil {
		return "", "", fs.WrapPathError(op, p, err)
	}
	if isReservedPath(backendKey) {
		return "", "", fs.WrapPathError(op, p, fs.ErrInvalidPath)
	}
	return backendKey, cleaned, nil
}

func (d *localFS) mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %w", fs.ErrNotFound, err)
	}
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("%w: %w", fs.ErrPermission, err)
	}
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%w: %w", fs.ErrAlreadyExists, err)
	}
	return err
}

func (d *localFS) Put(ctx context.Context, p string, r io.Reader, opts ...fs.PutOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("put", p); err != nil {
		return err
	}
	o := fs.ApplyPutOptions(opts...)
	if _, err := fs.ValidateMetadata(o.Metadata); err != nil {
		return fs.WrapPathError("put", p, err)
	}
	backendKey, _, err := d.resolveUserPath("put", p, false)
	if err != nil {
		return err
	}

	if err = d.root.MkdirAll(internalTmpDir, 0755); err != nil {
		return fs.WrapPathError("put", p, d.mapErr(err))
	}
	if parent := path.Dir(backendKey); parent != "." && parent != "" {
		if err = d.root.MkdirAll(parent, 0755); err != nil {
			return fs.WrapPathError("put", p, d.mapErr(err))
		}
	}

	perm := o.FileMode
	if perm == 0 {
		perm = 0644
	}
	tmpID, err := newUUID()
	if err != nil {
		return fs.WrapPathError("put", p, err)
	}
	tmpRel := internalTmpDir + "/put-" + tmpID
	f, err := d.root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fs.WrapPathError("put", p, d.mapErr(err))
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = d.root.Remove(tmpRel)
		}
	}()

	if r != nil {
		if _, err = io.Copy(f, r); err != nil {
			_ = f.Close()
			return fs.WrapPathError("put", p, err)
		}
	}
	if err = f.Close(); err != nil {
		return fs.WrapPathError("put", p, err)
	}
	if err = d.root.Chmod(tmpRel, perm); err != nil {
		return fs.WrapPathError("put", p, d.mapErr(err))
	}
	if err = d.root.Rename(tmpRel, backendKey); err != nil {
		return fs.WrapPathError("put", p, d.mapErr(err))
	}
	cleanup = false
	return nil
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}

func (d *localFS) Get(ctx context.Context, p string, opts ...fs.GetOption) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("get", p); err != nil {
		return nil, err
	}
	o := fs.ApplyGetOptions(opts...)
	backendKey, logical, err := d.resolveUserPath("get", p, true)
	if err != nil {
		return nil, err
	}
	if logical == "" {
		return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
	}

	f, err := d.root.Open(backendKey)
	if err != nil {
		return nil, fs.WrapPathError("get", p, d.mapErr(err))
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fs.WrapPathError("get", p, d.mapErr(err))
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, fs.WrapPathError("get", p, fs.ErrIsDir)
	}
	if o.Range == nil {
		return f, nil
	}

	offset, length, rerr := fs.SliceRange(info.Size(), o.Range)
	if rerr != nil {
		_ = f.Close()
		return nil, fs.WrapPathError("get", p, rerr)
	}
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fs.WrapPathError("get", p, err)
	}
	return &limitedReadCloser{
		Reader: io.LimitReader(f, length),
		Closer: f,
	}, nil
}

func (d *localFS) Stat(ctx context.Context, p string) (*fs.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("stat", p); err != nil {
		return nil, err
	}
	backendKey, logical, err := d.resolveUserPath("stat", p, true)
	if err != nil {
		return nil, err
	}
	if logical == "" {
		return &fs.ObjectInfo{
			Path:  "",
			Name:  ".",
			IsDir: true,
			Mode:  iofs.ModeDir | 0755,
		}, nil
	}
	info, err := d.root.Stat(backendKey)
	if err != nil {
		return nil, fs.WrapPathError("stat", p, d.mapErr(err))
	}
	return d.toObjectInfo(logical, info), nil
}

func (d *localFS) toObjectInfo(logical string, info iofs.FileInfo) *fs.ObjectInfo {
	size := info.Size()
	ct := ""
	if info.IsDir() {
		size = 0
	} else {
		ct = fs.TypeByExtension(logical)
	}
	return &fs.ObjectInfo{
		Path:        logical,
		Name:        path.Base(logical),
		Size:        size,
		ModTime:     info.ModTime().UTC(),
		IsDir:       info.IsDir(),
		ContentType: ct,
		Mode:        info.Mode(),
	}
}

func (d *localFS) Exists(ctx context.Context, p string) (bool, error) {
	_, err := d.Stat(ctx, p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotFound) {
		return false, nil
	}
	return false, err
}

func (d *localFS) Delete(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("delete", p); err != nil {
		return err
	}
	backendKey, logical, err := d.resolveUserPath("delete", p, true)
	if err != nil {
		return err
	}
	if logical == "" {
		return fs.WrapPathError("delete", p, fs.ErrIsDir)
	}
	info, err := d.root.Stat(backendKey)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fs.WrapPathError("delete", p, d.mapErr(err))
	}
	if info.IsDir() {
		return fs.WrapPathError("delete", p, fs.ErrIsDir)
	}
	if err = d.root.Remove(backendKey); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fs.WrapPathError("delete", p, d.mapErr(err))
	}
	return nil
}

func (d *localFS) DeleteBatch(ctx context.Context, paths []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("delete_batch", ""); err != nil {
		return err
	}
	keys := make([]string, 0, len(paths))
	for _, p := range paths {
		key, _, err := d.resolveUserPath("delete_batch", p, false)
		if err != nil {
			return err
		}
		keys = append(keys, key)
	}
	for i, key := range keys {
		if err := d.root.Remove(key); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fs.WrapPathError("delete_batch", paths[i], d.mapErr(err))
		}
	}
	return nil
}

func (d *localFS) Copy(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("copy", src); err != nil {
		return err
	}
	srcKey, _, err := d.resolveUserPath("copy", src, false)
	if err != nil {
		return err
	}
	dstKey, _, err := d.resolveUserPath("copy", dst, false)
	if err != nil {
		return err
	}
	f, err := d.root.Open(srcKey)
	if err != nil {
		return fs.WrapPathError("copy", src, d.mapErr(err))
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return fs.WrapPathError("copy", src, d.mapErr(err))
	}
	if info.IsDir() {
		return fs.WrapPathError("copy", src, fs.ErrIsDir)
	}
	if srcKey == dstKey {
		return nil
	}
	return d.Put(ctx, dst, f, fs.WithFileMode(info.Mode().Perm()))
}

func (d *localFS) Move(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("move", src); err != nil {
		return err
	}
	srcKey, _, err := d.resolveUserPath("move", src, false)
	if err != nil {
		return err
	}
	dstKey, _, err := d.resolveUserPath("move", dst, false)
	if err != nil {
		return err
	}
	info, err := d.root.Stat(srcKey)
	if err != nil {
		return fs.WrapPathError("move", src, d.mapErr(err))
	}
	if info.IsDir() {
		return fs.WrapPathError("move", src, fs.ErrIsDir)
	}
	if srcKey == dstKey {
		return nil
	}
	if parent := path.Dir(dstKey); parent != "." && parent != "" {
		if err = d.root.MkdirAll(parent, 0755); err != nil {
			return fs.WrapPathError("move", dst, d.mapErr(err))
		}
	}
	if err = d.root.Rename(srcKey, dstKey); err != nil {
		return fs.WrapPathError("move", src, d.mapErr(err))
	}
	return nil
}

func (d *localFS) Mkdir(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("mkdir", dir); err != nil {
		return err
	}
	backendKey, logical, err := d.resolveUserPath("mkdir", dir, true)
	if err != nil {
		return err
	}
	if logical == "" && backendKey == "" {
		return nil
	}
	if err = d.root.MkdirAll(backendKey, 0755); err != nil {
		return fs.WrapPathError("mkdir", dir, d.mapErr(err))
	}
	return nil
}

func (d *localFS) List(ctx context.Context, dir string, opts ...fs.ListOption) (*fs.ListResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("list", dir); err != nil {
		return nil, err
	}
	o := fs.ApplyListOptions(opts...)
	backendDir, _, err := d.resolveUserPath("list", dir, true)
	if err != nil {
		return nil, err
	}
	start := backendDir
	if start == "" {
		start = "."
	}

	var all []fs.ObjectInfo
	if o.Recursive {
		err = iofs.WalkDir(d.root.FS(), start, func(walkPath string, entry iofs.DirEntry, werr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if werr != nil {
				if errors.Is(werr, os.ErrNotExist) && walkPath == start {
					return nil
				}
				return werr
			}
			if walkPath == "." || walkPath == start {
				return nil
			}
			if isReservedPath(walkPath) {
				if entry.IsDir() {
					return iofs.SkipDir
				}
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			logical, ok := d.scope.FromBackend(walkPath)
			if !ok || logical == "" {
				return nil
			}
			if o.Cursor != "" && logical <= o.Cursor {
				return nil
			}
			info, ierr := entry.Info()
			if ierr != nil {
				return ierr
			}
			all = append(all, *d.toObjectInfo(logical, info))
			return nil
		})
		if err != nil {
			return nil, fs.WrapPathError("list", dir, d.mapErr(err))
		}
	} else {
		f, oerr := d.root.Open(start)
		if oerr != nil {
			if errors.Is(oerr, os.ErrNotExist) {
				return &fs.ListResult{}, nil
			}
			return nil, fs.WrapPathError("list", dir, d.mapErr(oerr))
		}
		entries, rerr := f.ReadDir(-1)
		_ = f.Close()
		if rerr != nil {
			return nil, fs.WrapPathError("list", dir, d.mapErr(rerr))
		}
		for _, entry := range entries {
			childBackend := entry.Name()
			if backendDir != "" {
				childBackend = backendDir + "/" + entry.Name()
			}
			if isReservedPath(childBackend) {
				continue
			}
			logical, ok := d.scope.FromBackend(childBackend)
			if !ok || logical == "" {
				continue
			}
			if o.Cursor != "" && logical <= o.Cursor {
				continue
			}
			info, ierr := entry.Info()
			if ierr != nil {
				continue
			}
			all = append(all, *d.toObjectInfo(logical, info))
		}
	}

	sort.Slice(all, func(i, j int) bool {
		return all[i].Path < all[j].Path
	})

	hasMore := len(all) > o.Limit
	var items []fs.ObjectInfo
	if hasMore {
		items = make([]fs.ObjectInfo, o.Limit)
		copy(items, all[:o.Limit])
	} else {
		items = all
	}
	var nextCursor string
	if hasMore && len(items) > 0 {
		nextCursor = items[len(items)-1].Path
	}
	return &fs.ListResult{
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}, nil
}

func (d *localFS) DeleteDir(ctx context.Context, dir string, opts ...fs.DirOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("delete_dir", dir); err != nil {
		return err
	}
	_ = fs.ApplyDirOptions(opts...)
	backendDir, _, err := d.resolveUserPath("delete_dir", dir, false)
	if err != nil {
		return err
	}
	if err = d.root.RemoveAll(backendDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fs.WrapPathError("delete_dir", dir, d.mapErr(err))
	}
	return nil
}

func (d *localFS) CopyDir(ctx context.Context, src, dst string, opts ...fs.DirOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("copy_dir", src); err != nil {
		return err
	}
	o := fs.ApplyDirOptions(opts...)
	srcBackend, _, err := d.resolveUserPath("copy_dir", src, false)
	if err != nil {
		return err
	}
	dstBackend, dstLogical, err := d.resolveUserPath("copy_dir", dst, false)
	if err != nil {
		return err
	}
	srcInfo, err := d.root.Stat(srcBackend)
	if err != nil {
		return fs.WrapPathError("copy_dir", src, d.mapErr(err))
	}
	if !srcInfo.IsDir() {
		return fs.WrapPathError("copy_dir", src, fs.ErrNotDir)
	}

	if dstBackend == srcBackend || strings.HasPrefix(dstBackend, srcBackend+"/") {
		return fs.WrapPathError("copy_dir", dst, fs.ErrInvalidPath)
	}

	type copyItem struct {
		srcLogical string
		dstLogical string
	}
	var (
		dirs  []string
		files []copyItem
	)

	err = iofs.WalkDir(d.root.FS(), srcBackend, func(walkPath string, entry iofs.DirEntry, werr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if werr != nil {
			return werr
		}
		if walkPath == srcBackend {
			return nil
		}
		rel := strings.TrimPrefix(walkPath, srcBackend+"/")
		if entry.IsDir() {
			dirs = append(dirs, dstBackend+"/"+rel)
			return nil
		}
		srcLog, ok := d.scope.FromBackend(walkPath)
		if !ok {
			return nil
		}
		files = append(files, copyItem{
			srcLogical: srcLog,
			dstLogical: dstLogical + "/" + rel,
		})
		return nil
	})
	if err != nil {
		return fs.WrapPathError("copy_dir", src, d.mapErr(err))
	}
	if err = d.root.MkdirAll(dstBackend, 0755); err != nil {
		return fs.WrapPathError("copy_dir", dst, d.mapErr(err))
	}
	for _, dirPath := range dirs {
		if err = d.root.MkdirAll(dirPath, 0755); err != nil {
			return fs.WrapPathError("copy_dir", dst, d.mapErr(err))
		}
	}

	sem := make(chan struct{}, o.Concurrency)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
loop:
	for _, item := range files {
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
		wg.Add(1)
		go func(it copyItem) {
			defer func() {
				<-sem
				wg.Done()
			}()
			if cerr := d.Copy(ctx, it.srcLogical, it.dstLogical); cerr != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = cerr
				}
				errMu.Unlock()
			}
		}(item)
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func (d *localFS) MoveDir(ctx context.Context, src, dst string, opts ...fs.DirOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("move_dir", src); err != nil {
		return err
	}
	srcBackend, _, err := d.resolveUserPath("move_dir", src, false)
	if err != nil {
		return err
	}
	dstBackend, _, err := d.resolveUserPath("move_dir", dst, false)
	if err != nil {
		return err
	}
	srcInfo, err := d.root.Stat(srcBackend)
	if err != nil {
		return fs.WrapPathError("move_dir", src, d.mapErr(err))
	}
	if !srcInfo.IsDir() {
		return fs.WrapPathError("move_dir", src, fs.ErrNotDir)
	}
	if srcBackend == dstBackend {
		return nil
	}
	if strings.HasPrefix(dstBackend, srcBackend+"/") {
		return fs.WrapPathError("move_dir", dst, fs.ErrInvalidPath)
	}
	if parent := path.Dir(dstBackend); parent != "." && parent != "" {
		if err = d.root.MkdirAll(parent, 0755); err != nil {
			return fs.WrapPathError("move_dir", dst, d.mapErr(err))
		}
	}
	// 优先原子 Rename；若目标已存在且非空导致 Rename 失败，则回退为 CopyDir + DeleteDir
	if err = d.root.Rename(srcBackend, dstBackend); err == nil {
		return nil
	}
	if err = d.CopyDir(ctx, src, dst, opts...); err != nil {
		return err
	}
	return d.DeleteDir(ctx, src, opts...)
}

func (d *localFS) OpenFile(ctx context.Context, p string, flag int, perm iofs.FileMode) (fs.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("open_file", p); err != nil {
		return nil, err
	}
	backendKey, _, err := d.resolveUserPath("open_file", p, false)
	if err != nil {
		return nil, err
	}
	if flag&os.O_CREATE != 0 {
		if parent := path.Dir(backendKey); parent != "." && parent != "" {
			if err = d.root.MkdirAll(parent, 0755); err != nil {
				return nil, fs.WrapPathError("open_file", p, d.mapErr(err))
			}
		}
	}
	f, err := d.root.OpenFile(backendKey, flag, perm)
	if err != nil {
		return nil, fs.WrapPathError("open_file", p, d.mapErr(err))
	}
	return f, nil
}

func (d *localFS) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.mu.Unlock()
	return d.root.Close()
}
