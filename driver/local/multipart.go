package local

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/goairix/fs/v2"
)

var _ fs.MultipartUploader = (*localFS)(nil)

func (d *localFS) InitMultipart(ctx context.Context, p string, opts ...fs.MultipartInitOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := d.checkOpen("init_multipart", p); err != nil {
		return "", err
	}
	o := fs.ApplyMultipartInitOptions(opts...)
	if _, err := fs.ValidateMetadata(o.Metadata); err != nil {
		return "", fs.WrapPathError("init_multipart", p, err)
	}
	_, logical, err := d.resolveUserPath("init_multipart", p, false)
	if err != nil {
		return "", err
	}
	uploadID, err := newUUID()
	if err != nil {
		return "", fs.WrapPathError("init_multipart", p, err)
	}
	state := &MultipartState{
		Path:       logical,
		UploadID:   uploadID,
		Parts:      make(map[int]PartState),
		CreateTime: time.Now().UTC(),
	}
	d.mu.Lock()
	err = d.storage.Save(ctx, state)
	d.mu.Unlock()
	if err != nil {
		return "", fs.WrapPathError("init_multipart", p, err)
	}
	return uploadID, nil
}

func (d *localFS) UploadPart(ctx context.Context, p, uploadID string, partNumber int, r io.Reader, size int64) (fs.MultipartPart, error) {
	if err := ctx.Err(); err != nil {
		return fs.MultipartPart{}, err
	}
	if err := d.checkOpen("upload_part", p); err != nil {
		return fs.MultipartPart{}, err
	}
	if partNumber < 1 || partNumber > fs.MaxMultipartParts || size < 0 {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, fs.ErrInvalidArgument)
	}
	_, logical, err := d.resolveUserPath("upload_part", p, false)
	if err != nil {
		return fs.MultipartPart{}, err
	}

	// 校验任务存在（短暂持锁，不阻塞分片 I/O）
	d.mu.Lock()
	state, err := d.storage.Get(ctx, uploadID)
	d.mu.Unlock()
	if err != nil {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, err)
	}
	if state == nil || state.Path != logical {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, fs.ErrNotFound)
	}

	if err = os.MkdirAll(d.tempDir, 0755); err != nil {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, err)
	}
	suffix, err := newUUID()
	if err != nil {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, err)
	}
	relFile := fmt.Sprintf("part-%s-%d-%s", uploadID, partNumber, suffix)
	fullPartPath := filepath.Join(d.tempDir, relFile)

	f, err := os.OpenFile(fullPartPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, err)
	}
	if r == nil {
		r = bytes.NewReader(nil)
	}
	hasher := md5.New()
	written, copyErr := io.Copy(f, io.TeeReader(r, hasher))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(fullPartPath)
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(fullPartPath)
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, closeErr)
	}
	if written != size {
		_ = os.Remove(fullPartPath)
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, fmt.Errorf("size mismatch (%d != %d): %w", written, size, fs.ErrInvalidArgument))
	}
	etag := hex.EncodeToString(hasher.Sum(nil))

	// 短暂持锁更新分片状态
	d.mu.Lock()
	latest, err := d.storage.Get(ctx, uploadID)
	if err != nil || latest == nil {
		d.mu.Unlock()
		_ = os.Remove(fullPartPath)
		if err == nil {
			err = fs.ErrNotFound
		}
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, err)
	}
	if latest.Parts == nil {
		latest.Parts = make(map[int]PartState)
	}
	oldPart := latest.Parts[partNumber]
	latest.Parts[partNumber] = PartState{
		File: relFile,
		ETag: etag,
		Size: written,
	}
	if err = d.storage.Save(ctx, latest); err != nil {
		d.mu.Unlock()
		_ = os.Remove(fullPartPath)
		return fs.MultipartPart{}, fs.WrapPathError("upload_part", p, err)
	}
	d.mu.Unlock()

	if oldPart.File != "" && oldPart.File != relFile {
		_ = os.Remove(filepath.Join(d.tempDir, oldPart.File))
	}
	return fs.MultipartPart{PartNumber: partNumber, ETag: etag, Size: written}, nil
}

func (d *localFS) CompleteMultipart(ctx context.Context, p, uploadID string, parts []fs.MultipartPart) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("complete_multipart", p); err != nil {
		return err
	}
	if len(parts) == 0 {
		return fs.WrapPathError("complete_multipart", p, fs.ErrInvalidArgument)
	}
	backendKey, logical, err := d.resolveUserPath("complete_multipart", p, false)
	if err != nil {
		return err
	}

	// 短暂持锁读取分片快照，锁外执行合并 I/O
	d.mu.Lock()
	state, err := d.storage.Get(ctx, uploadID)
	if err != nil {
		d.mu.Unlock()
		return fs.WrapPathError("complete_multipart", p, err)
	}
	if state == nil || state.Path != logical {
		d.mu.Unlock()
		return fs.WrapPathError("complete_multipart", p, fs.ErrNotFound)
	}
	orderedFiles := make([]string, len(parts))
	for i, part := range parts {
		ps, ok := state.Parts[part.PartNumber]
		if !ok || ps.ETag != part.ETag || ps.File == "" {
			d.mu.Unlock()
			return fs.WrapPathError("complete_multipart", p, fs.ErrInvalidArgument)
		}
		orderedFiles[i] = filepath.Join(d.tempDir, ps.File)
	}
	allFiles := make([]string, 0, len(state.Parts))
	for _, ps := range state.Parts {
		if ps.File != "" {
			allFiles = append(allFiles, filepath.Join(d.tempDir, ps.File))
		}
	}
	d.mu.Unlock()

	// 确保 .fs/tmp 与目标父目录存在（均在 os.Root 内完成）
	if err = d.root.MkdirAll(internalTmpDir, 0755); err != nil {
		return fs.WrapPathError("complete_multipart", p, d.mapErr(err))
	}
	if parent := path.Dir(backendKey); parent != "." && parent != "" {
		if err = d.root.MkdirAll(parent, 0755); err != nil {
			return fs.WrapPathError("complete_multipart", p, d.mapErr(err))
		}
	}

	// 在 .fs/tmp 中流式合并（天然支持 TempDir 位于不同磁盘的情况），完成后原子 Rename
	tmpID, err := newUUID()
	if err != nil {
		return fs.WrapPathError("complete_multipart", p, err)
	}
	tmpRel := internalTmpDir + "/merge-" + tmpID
	staging, err := d.root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fs.WrapPathError("complete_multipart", p, d.mapErr(err))
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = d.root.Remove(tmpRel)
		}
	}()

	for _, partPath := range orderedFiles {
		if err = ctx.Err(); err != nil {
			_ = staging.Close()
			return err
		}
		pf, oerr := os.Open(partPath)
		if oerr != nil {
			_ = staging.Close()
			return fs.WrapPathError("complete_multipart", p, d.mapErr(oerr))
		}
		_, cerr := io.Copy(staging, pf)
		_ = pf.Close()
		if cerr != nil {
			_ = staging.Close()
			return fs.WrapPathError("complete_multipart", p, cerr)
		}
	}
	if err = staging.Close(); err != nil {
		return fs.WrapPathError("complete_multipart", p, err)
	}
	if err = d.root.Chmod(tmpRel, 0644); err != nil {
		return fs.WrapPathError("complete_multipart", p, d.mapErr(err))
	}
	if err = d.root.Rename(tmpRel, backendKey); err != nil {
		return fs.WrapPathError("complete_multipart", p, d.mapErr(err))
	}
	cleanupTmp = false

	// 合并成功后短暂持锁清理状态和分片文件
	d.mu.Lock()
	if latest, gerr := d.storage.Get(ctx, uploadID); gerr == nil && latest != nil {
		for _, ps := range latest.Parts {
			if ps.File != "" {
				_ = os.Remove(filepath.Join(d.tempDir, ps.File))
			}
		}
	}
	_ = d.storage.Delete(ctx, uploadID)
	d.mu.Unlock()

	for _, fpath := range allFiles {
		_ = os.Remove(fpath)
	}
	return nil
}

func (d *localFS) AbortMultipart(ctx context.Context, p, uploadID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("abort_multipart", p); err != nil {
		return err
	}
	_, logical, err := d.resolveUserPath("abort_multipart", p, false)
	if err != nil {
		return err
	}

	d.mu.Lock()
	state, err := d.storage.Get(ctx, uploadID)
	if err != nil {
		d.mu.Unlock()
		if errors.Is(err, fs.ErrNotFound) {
			return nil
		}
		return fs.WrapPathError("abort_multipart", p, err)
	}
	if state == nil || state.Path != logical {
		d.mu.Unlock()
		return nil
	}
	_ = d.storage.Delete(ctx, uploadID)
	d.mu.Unlock()

	for _, ps := range state.Parts {
		if ps.File != "" {
			_ = os.Remove(filepath.Join(d.tempDir, ps.File))
		}
	}
	return nil
}

func (d *localFS) ListMultiparts(ctx context.Context, opts ...fs.MultipartListOption) ([]fs.MultipartUpload, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("list_multiparts", ""); err != nil {
		return nil, err
	}
	o := fs.ApplyMultipartListOptions(opts...)
	prefix := ""
	if o.Prefix != "" {
		cleanPrefix, err := fs.CleanPath(o.Prefix)
		if err != nil {
			return nil, fs.WrapPathError("list_multiparts", o.Prefix, err)
		}
		prefix = cleanPrefix
		if strings.HasSuffix(o.Prefix, "/") && prefix != "" {
			prefix += "/"
		}
	}

	d.mu.Lock()
	states, err := d.storage.List(ctx)
	d.mu.Unlock()
	if err != nil {
		return nil, fs.WrapPathError("list_multiparts", "", err)
	}

	out := make([]fs.MultipartUpload, 0, len(states))
	for _, st := range states {
		if st == nil {
			continue
		}
		if prefix != "" && !strings.HasPrefix(st.Path, prefix) {
			continue
		}
		out = append(out, fs.MultipartUpload{
			UploadID:   st.UploadID,
			Path:       st.Path,
			CreateTime: st.CreateTime,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].UploadID < out[j].UploadID
	})
	return out, nil
}

func (d *localFS) ListParts(ctx context.Context, p, uploadID string) ([]fs.MultipartPart, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("list_parts", p); err != nil {
		return nil, err
	}
	_, logical, err := d.resolveUserPath("list_parts", p, false)
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	state, err := d.storage.Get(ctx, uploadID)
	d.mu.Unlock()
	if err != nil {
		return nil, fs.WrapPathError("list_parts", p, err)
	}
	if state == nil || state.Path != logical {
		return nil, fs.WrapPathError("list_parts", p, fs.ErrNotFound)
	}

	parts := make([]fs.MultipartPart, 0, len(state.Parts))
	for num, ps := range state.Parts {
		parts = append(parts, fs.MultipartPart{
			PartNumber: num,
			ETag:       ps.ETag,
			Size:       ps.Size,
		})
	}
	sort.Slice(parts, func(i, j int) bool {
		return parts[i].PartNumber < parts[j].PartNumber
	})
	return parts, nil
}
