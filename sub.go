package fs

import (
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"path"
	"strings"
	"sync"
)

// Sub 返回以 subPath 为根的子文件系统视图，复用底层 fsys 的客户端与连接池。
//   - fsys 为 nil 返回 ErrInvalidArgument；subPath 经 NewPathScope 校验（拒绝 .. / \ / NUL）；
//   - 嵌套 Sub 按层包装，保证每层 Close 语义独立；
//   - 返回值通过 fs.As* 精确保留底层已实现的可选能力接口，绝不误暴露未实现的接口；
//   - 调用子视图的 Close() 仅关闭子视图自身（后续操作返回 io/fs.ErrClosed），不会关闭底层 fsys。
func Sub(fsys FS, subPath string) (FS, error) {
	if fsys == nil {
		return nil, fmt.Errorf("fs: nil base FS: %w", ErrInvalidArgument)
	}
	scope, err := NewPathScope(subPath)
	if err != nil {
		return nil, err
	}
	return &subFS{
		parent: fsys,
		scope:  scope,
	}, nil
}

type subFS struct {
	parent FS
	scope  PathScope

	mu     sync.RWMutex
	closed bool
}

var (
	_ FS                        = (*subFS)(nil)
	_ MultipartUploaderProvider = (*subFS)(nil)
	_ URLResolverProvider       = (*subFS)(nil)
	_ URLSignerProvider         = (*subFS)(nil)
	_ MetadataUpdaterProvider   = (*subFS)(nil)
	_ BatchDeleterProvider      = (*subFS)(nil)
	_ NativeFileFSProvider      = (*subFS)(nil)
	_ PostPolicySignerProvider  = (*subFS)(nil)
	_ TaggerProvider            = (*subFS)(nil)
)

func (s *subFS) checkOpen(op, p string) error {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return WrapPathError(op, p, iofs.ErrClosed)
	}
	return nil
}

// rewriteErr 剥离底层 *PathError 中暴露的内部 SubPath 前缀，防止多租户路径泄漏。
func (s *subFS) rewriteErr(err error) error {
	if err == nil || s.scope.SubPath() == "" {
		return err
	}
	var pe *PathError
	if direct, ok := err.(*PathError); ok {
		pe = direct
	} else if !errors.As(err, &pe) {
		return err
	}
	if pe != nil && pe.Path != "" {
		if logical, ok := s.scope.FromBackend(pe.Path); ok {
			return &PathError{
				Op:   pe.Op,
				Path: logical,
				Err:  pe.Err,
			}
		}
	}
	return err
}

func (s *subFS) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func (s *subFS) mapRequiredPath(op, p string) (string, error) {
	key, err := s.scope.ToBackend(p)
	if err != nil {
		return "", WrapPathError(op, p, err)
	}
	logical, _ := s.scope.FromBackend(key)
	if logical == "" {
		return "", WrapPathError(op, p, ErrInvalidPath)
	}
	return key, nil
}

func (s *subFS) Put(ctx context.Context, p string, r io.Reader, opts ...PutOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkOpen("put", p); err != nil {
		return err
	}
	key, err := s.mapRequiredPath("put", p)
	if err != nil {
		return err
	}
	return s.rewriteErr(s.parent.Put(ctx, key, r, opts...))
}

func (s *subFS) Get(ctx context.Context, p string, opts ...GetOption) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.checkOpen("get", p); err != nil {
		return nil, err
	}
	key, err := s.scope.ToBackend(p)
	if err != nil {
		return nil, WrapPathError("get", p, err)
	}
	if logical, _ := s.scope.FromBackend(key); logical == "" {
		return nil, WrapPathError("get", p, ErrIsDir)
	}
	rc, err := s.parent.Get(ctx, key, opts...)
	return rc, s.rewriteErr(err)
}

func (s *subFS) Stat(ctx context.Context, p string) (*ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.checkOpen("stat", p); err != nil {
		return nil, err
	}
	key, err := s.scope.ToBackend(p)
	if err != nil {
		return nil, WrapPathError("stat", p, err)
	}
	if logical, _ := s.scope.FromBackend(key); logical == "" {
		if _, eerr := s.parent.Exists(ctx, s.scope.SubPath()); eerr != nil {
			return nil, s.rewriteErr(eerr)
		}
		return &ObjectInfo{
			Path:  "",
			Name:  ".",
			IsDir: true,
			Mode:  iofs.ModeDir | 0755,
		}, nil
	}
	info, err := s.parent.Stat(ctx, key)
	if err != nil {
		return nil, s.rewriteErr(err)
	}
	if info == nil {
		return nil, WrapPathError("stat", p, ErrNotFound)
	}
	cp := *info
	if logical, ok := s.scope.FromBackend(cp.Path); ok {
		cp.Path = logical
		if logical == "" {
			cp.Name = "."
		} else {
			cp.Name = path.Base(logical)
		}
	}
	return &cp, nil
}

func (s *subFS) Exists(ctx context.Context, p string) (bool, error) {
	_, err := s.Stat(ctx, p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return false, err
}

func (s *subFS) Delete(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkOpen("delete", p); err != nil {
		return err
	}
	key, err := s.scope.ToBackend(p)
	if err != nil {
		return WrapPathError("delete", p, err)
	}
	if logical, _ := s.scope.FromBackend(key); logical == "" {
		return WrapPathError("delete", p, ErrIsDir)
	}
	return s.rewriteErr(s.parent.Delete(ctx, key))
}

func (s *subFS) Copy(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkOpen("copy", src); err != nil {
		return err
	}
	srcKey, err := s.mapRequiredPath("copy", src)
	if err != nil {
		return err
	}
	dstKey, err := s.mapRequiredPath("copy", dst)
	if err != nil {
		return err
	}
	return s.rewriteErr(s.parent.Copy(ctx, srcKey, dstKey))
}

func (s *subFS) Move(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkOpen("move", src); err != nil {
		return err
	}
	srcKey, err := s.mapRequiredPath("move", src)
	if err != nil {
		return err
	}
	dstKey, err := s.mapRequiredPath("move", dst)
	if err != nil {
		return err
	}
	return s.rewriteErr(s.parent.Move(ctx, srcKey, dstKey))
}

func (s *subFS) List(ctx context.Context, dir string, opts ...ListOption) (*ListResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.checkOpen("list", dir); err != nil {
		return nil, err
	}
	backendDir, err := s.scope.ToBackend(dir)
	if err != nil {
		return nil, WrapPathError("list", dir, err)
	}
	res, err := s.parent.List(ctx, backendDir, opts...)
	if err != nil {
		return nil, s.rewriteErr(err)
	}
	if res == nil {
		return &ListResult{}, nil
	}
	items := make([]ObjectInfo, 0, len(res.Items))
	for _, item := range res.Items {
		logical, ok := s.scope.FromBackend(item.Path)
		if !ok || logical == "" {
			continue
		}
		cp := item
		cp.Path = logical
		cp.Name = path.Base(logical)
		items = append(items, cp)
	}
	return &ListResult{
		Items:      items,
		NextCursor: res.NextCursor,
		HasMore:    res.HasMore,
	}, nil
}

func (s *subFS) Mkdir(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkOpen("mkdir", dir); err != nil {
		return err
	}
	key, err := s.scope.ToBackend(dir)
	if err != nil {
		return WrapPathError("mkdir", dir, err)
	}
	if key == "" {
		return s.rewriteErr(s.parent.Mkdir(ctx, ""))
	}
	return s.rewriteErr(s.parent.Mkdir(ctx, key))
}

func (s *subFS) DeleteDir(ctx context.Context, dir string, opts ...DirOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkOpen("delete_dir", dir); err != nil {
		return err
	}
	key, err := s.mapRequiredPath("delete_dir", dir)
	if err != nil {
		return err
	}
	return s.rewriteErr(s.parent.DeleteDir(ctx, key, opts...))
}

func (s *subFS) CopyDir(ctx context.Context, src, dst string, opts ...DirOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkOpen("copy_dir", src); err != nil {
		return err
	}
	srcKey, err := s.mapRequiredPath("copy_dir", src)
	if err != nil {
		return err
	}
	dstKey, err := s.mapRequiredPath("copy_dir", dst)
	if err != nil {
		return err
	}
	return s.rewriteErr(s.parent.CopyDir(ctx, srcKey, dstKey, opts...))
}

func (s *subFS) MoveDir(ctx context.Context, src, dst string, opts ...DirOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkOpen("move_dir", src); err != nil {
		return err
	}
	srcKey, err := s.mapRequiredPath("move_dir", src)
	if err != nil {
		return err
	}
	dstKey, err := s.mapRequiredPath("move_dir", dst)
	if err != nil {
		return err
	}
	return s.rewriteErr(s.parent.MoveDir(ctx, srcKey, dstKey, opts...))
}

// --- 可选能力委托 ---

func (s *subFS) AsMultipartUploader() (MultipartUploader, bool) {
	u, ok := AsMultipartUploader(s.parent)
	if !ok {
		return nil, false
	}
	return &subMultipartUploader{sub: s, inner: u}, true
}

func (s *subFS) AsURLResolver() (URLResolver, bool) {
	r, ok := AsURLResolver(s.parent)
	if !ok {
		return nil, false
	}
	return &subURLResolver{sub: s, inner: r}, true
}

func (s *subFS) AsURLSigner() (URLSigner, bool) {
	sg, ok := AsURLSigner(s.parent)
	if !ok {
		return nil, false
	}
	return &subURLSigner{sub: s, inner: sg}, true
}

func (s *subFS) AsMetadataUpdater() (MetadataUpdater, bool) {
	m, ok := AsMetadataUpdater(s.parent)
	if !ok {
		return nil, false
	}
	return &subMetadataUpdater{sub: s, inner: m}, true
}

func (s *subFS) AsBatchDeleter() (BatchDeleter, bool) {
	b, ok := AsBatchDeleter(s.parent)
	if !ok {
		return nil, false
	}
	return &subBatchDeleter{sub: s, inner: b}, true
}

func (s *subFS) AsNativeFileFS() (NativeFileFS, bool) {
	n, ok := AsNativeFileFS(s.parent)
	if !ok {
		return nil, false
	}
	return &subNativeFileFS{sub: s, inner: n}, true
}

func (s *subFS) AsPostPolicySigner() (PostPolicySigner, bool) {
	p, ok := AsPostPolicySigner(s.parent)
	if !ok {
		return nil, false
	}
	return &subPostPolicySigner{sub: s, inner: p}, true
}

func (s *subFS) AsTagger() (Tagger, bool) {
	t, ok := AsTagger(s.parent)
	if !ok {
		return nil, false
	}
	return &subTagger{sub: s, inner: t}, true
}

// --- Scoped 能力适配器 ---

type subMultipartUploader struct {
	sub   *subFS
	inner MultipartUploader
}

func (u *subMultipartUploader) InitMultipart(ctx context.Context, p string, opts ...MultipartInitOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := u.sub.checkOpen("init_multipart", p); err != nil {
		return "", err
	}
	key, err := u.sub.mapRequiredPath("init_multipart", p)
	if err != nil {
		return "", err
	}
	id, err := u.inner.InitMultipart(ctx, key, opts...)
	return id, u.sub.rewriteErr(err)
}

func (u *subMultipartUploader) UploadPart(ctx context.Context, p, uploadID string, partNumber int, r io.Reader, size int64) (MultipartPart, error) {
	if err := ctx.Err(); err != nil {
		return MultipartPart{}, err
	}
	if err := u.sub.checkOpen("upload_part", p); err != nil {
		return MultipartPart{}, err
	}
	key, err := u.sub.mapRequiredPath("upload_part", p)
	if err != nil {
		return MultipartPart{}, err
	}
	part, err := u.inner.UploadPart(ctx, key, uploadID, partNumber, r, size)
	return part, u.sub.rewriteErr(err)
}

func (u *subMultipartUploader) CompleteMultipart(ctx context.Context, p, uploadID string, parts []MultipartPart) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := u.sub.checkOpen("complete_multipart", p); err != nil {
		return err
	}
	key, err := u.sub.mapRequiredPath("complete_multipart", p)
	if err != nil {
		return err
	}
	return u.sub.rewriteErr(u.inner.CompleteMultipart(ctx, key, uploadID, parts))
}

func (u *subMultipartUploader) AbortMultipart(ctx context.Context, p, uploadID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := u.sub.checkOpen("abort_multipart", p); err != nil {
		return err
	}
	key, err := u.sub.mapRequiredPath("abort_multipart", p)
	if err != nil {
		return err
	}
	return u.sub.rewriteErr(u.inner.AbortMultipart(ctx, key, uploadID))
}

func (u *subMultipartUploader) ListMultiparts(ctx context.Context, opts ...MultipartListOption) ([]MultipartUpload, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := u.sub.checkOpen("list_multiparts", ""); err != nil {
		return nil, err
	}
	o := ApplyMultipartListOptions(opts...)
	var backendPrefix string
	if o.Prefix == "" {
		var err error
		backendPrefix, err = u.sub.scope.ToBackendPrefix("")
		if err != nil {
			return nil, WrapPathError("list_multiparts", "", err)
		}
	} else {
		cleanPrefix, err := CleanPath(o.Prefix)
		if err != nil {
			return nil, WrapPathError("list_multiparts", o.Prefix, err)
		}
		if strings.HasSuffix(o.Prefix, "/") && cleanPrefix != "" {
			backendPrefix, err = u.sub.scope.ToBackendPrefix(cleanPrefix)
		} else {
			backendPrefix, err = u.sub.scope.ToBackend(cleanPrefix)
		}
		if err != nil {
			return nil, WrapPathError("list_multiparts", o.Prefix, err)
		}
	}

	var parentOpts []MultipartListOption
	if backendPrefix != "" {
		parentOpts = append(parentOpts, WithPrefix(backendPrefix))
	}
	raw, err := u.inner.ListMultiparts(ctx, parentOpts...)
	if err != nil {
		return nil, u.sub.rewriteErr(err)
	}
	out := make([]MultipartUpload, 0, len(raw))
	for _, item := range raw {
		logical, ok := u.sub.scope.FromBackend(item.Path)
		if !ok || logical == "" {
			continue
		}
		item.Path = logical
		out = append(out, item)
	}
	return out, nil
}

func (u *subMultipartUploader) ListParts(ctx context.Context, p, uploadID string) ([]MultipartPart, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := u.sub.checkOpen("list_parts", p); err != nil {
		return nil, err
	}
	key, err := u.sub.mapRequiredPath("list_parts", p)
	if err != nil {
		return nil, err
	}
	parts, err := u.inner.ListParts(ctx, key, uploadID)
	return parts, u.sub.rewriteErr(err)
}

type subURLResolver struct {
	sub   *subFS
	inner URLResolver
}

func (r *subURLResolver) URL(ctx context.Context, p string, opts ...URLOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := r.sub.checkOpen("url", p); err != nil {
		return "", err
	}
	key, err := r.sub.scope.ToBackend(p)
	if err != nil {
		return "", WrapPathError("url", p, err)
	}
	u, err := r.inner.URL(ctx, key, opts...)
	return u, r.sub.rewriteErr(err)
}

func (r *subURLResolver) ParsePath(rawURL string) (string, error) {
	if err := r.sub.checkOpen("parse_path", rawURL); err != nil {
		return "", err
	}
	parentPath, err := r.inner.ParsePath(rawURL)
	if err != nil {
		return "", err
	}
	logical, ok := r.sub.scope.FromBackend(parentPath)
	if !ok {
		return "", fmt.Errorf("fs: url %q outside sub scope: %w", rawURL, ErrInvalidArgument)
	}
	return logical, nil
}

type subURLSigner struct {
	sub   *subFS
	inner URLSigner
}

func (g *subURLSigner) SignGetURL(ctx context.Context, p string, opts ...URLOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := g.sub.checkOpen("sign_get_url", p); err != nil {
		return "", err
	}
	key, err := g.sub.scope.ToBackend(p)
	if err != nil {
		return "", WrapPathError("sign_get_url", p, err)
	}
	u, err := g.inner.SignGetURL(ctx, key, opts...)
	return u, g.sub.rewriteErr(err)
}

func (g *subURLSigner) SignPutURL(ctx context.Context, p string, opts ...URLOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := g.sub.checkOpen("sign_put_url", p); err != nil {
		return "", err
	}
	key, err := g.sub.scope.ToBackend(p)
	if err != nil {
		return "", WrapPathError("sign_put_url", p, err)
	}
	u, err := g.inner.SignPutURL(ctx, key, opts...)
	return u, g.sub.rewriteErr(err)
}

type subMetadataUpdater struct {
	sub   *subFS
	inner MetadataUpdater
}

func (m *subMetadataUpdater) GetMetadata(ctx context.Context, p string) (Metadata, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.sub.checkOpen("get_metadata", p); err != nil {
		return nil, err
	}
	key, err := m.sub.scope.ToBackend(p)
	if err != nil {
		return nil, WrapPathError("get_metadata", p, err)
	}
	meta, err := m.inner.GetMetadata(ctx, key)
	return meta, m.sub.rewriteErr(err)
}

func (m *subMetadataUpdater) SetMetadata(ctx context.Context, p string, metadata Metadata, opts ...MetadataOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.sub.checkOpen("set_metadata", p); err != nil {
		return err
	}
	key, err := m.sub.scope.ToBackend(p)
	if err != nil {
		return WrapPathError("set_metadata", p, err)
	}
	return m.sub.rewriteErr(m.inner.SetMetadata(ctx, key, metadata, opts...))
}

type subBatchDeleter struct {
	sub   *subFS
	inner BatchDeleter
}

func (b *subBatchDeleter) DeleteBatch(ctx context.Context, paths []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.sub.checkOpen("delete_batch", ""); err != nil {
		return err
	}
	mapped := make([]string, 0, len(paths))
	for _, p := range paths {
		key, err := b.sub.mapRequiredPath("delete_batch", p)
		if err != nil {
			return err
		}
		mapped = append(mapped, key)
	}
	return b.sub.rewriteErr(b.inner.DeleteBatch(ctx, mapped))
}

type subNativeFileFS struct {
	sub   *subFS
	inner NativeFileFS
}

func (n *subNativeFileFS) OpenFile(ctx context.Context, p string, flag int, perm iofs.FileMode) (File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := n.sub.checkOpen("open_file", p); err != nil {
		return nil, err
	}
	key, err := n.sub.mapRequiredPath("open_file", p)
	if err != nil {
		return nil, err
	}
	f, err := n.inner.OpenFile(ctx, key, flag, perm)
	return f, n.sub.rewriteErr(err)
}

type subPostPolicySigner struct {
	sub   *subFS
	inner PostPolicySigner
}

func (p *subPostPolicySigner) SignPostPolicy(ctx context.Context, objPath string, opts ...PostPolicyOption) (*PostPolicy, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.sub.checkOpen("sign_post_policy", objPath); err != nil {
		return nil, err
	}
	key, err := p.sub.mapRequiredPath("sign_post_policy", objPath)
	if err != nil {
		return nil, err
	}
	policy, err := p.inner.SignPostPolicy(ctx, key, opts...)
	return policy, p.sub.rewriteErr(err)
}

type subTagger struct {
	sub   *subFS
	inner Tagger
}

func (t *subTagger) GetTags(ctx context.Context, p string) (Tags, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := t.sub.checkOpen("get_tags", p); err != nil {
		return nil, err
	}
	key, err := t.sub.mapRequiredPath("get_tags", p)
	if err != nil {
		return nil, err
	}
	tags, err := t.inner.GetTags(ctx, key)
	return tags, t.sub.rewriteErr(err)
}

func (t *subTagger) SetTags(ctx context.Context, p string, tags Tags) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := t.sub.checkOpen("set_tags", p); err != nil {
		return err
	}
	key, err := t.sub.mapRequiredPath("set_tags", p)
	if err != nil {
		return err
	}
	return t.sub.rewriteErr(t.inner.SetTags(ctx, key, tags))
}

func (t *subTagger) DeleteTags(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := t.sub.checkOpen("delete_tags", p); err != nil {
		return err
	}
	key, err := t.sub.mapRequiredPath("delete_tags", p)
	if err != nil {
		return err
	}
	return t.sub.rewriteErr(t.inner.DeleteTags(ctx, key))
}
