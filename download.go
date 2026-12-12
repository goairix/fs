package fs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const downloadCopyBufSize = 32 << 10 // 每个下载 worker 固定 32 KiB 缓冲，避免按 partSize 分配大缓冲

var downloadBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, downloadCopyBufSize)
		return &b
	},
}

type downloadMeta struct {
	ETag      string       `json:"etag"`
	Size      int64        `json:"size"`
	PartSize  int64        `json:"part_size"`
	Completed map[int]bool `json:"completed"`
}

// Download 并发分片下载对象内容到任意 io.WriterAt（如 *os.File 或内存缓冲）。
//   - 小文件（<= PartSize）或单并发走单流 Get 顺序写入；
//   - 多片并发下载时每个 worker 仅使用固定 32 KiB 缓冲，逐片校验读取字节数防截断；
//   - 多片下载结束后若远端提供 ETag，会再次 Stat 复核 ETag/Size 未在下载期间变更。
func Download(ctx context.Context, fsys FS, p string, dst io.WriterAt, opts ...DownloadOption) (*ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fsys == nil || dst == nil {
		return nil, fmt.Errorf("fs: nil FS or WriterAt in Download: %w", ErrInvalidArgument)
	}
	cleanPath, err := CleanPath(p)
	if err != nil || cleanPath == "" {
		return nil, WrapPathError("download", p, ErrInvalidPath)
	}

	o := ApplyDownloadOptions(opts...)
	info, err := fsys.Stat(ctx, cleanPath)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, WrapPathError("download", p, ErrNotFound)
	}
	if info.IsDir {
		return nil, WrapPathError("download", p, ErrIsDir)
	}

	tracker := newProgressTracker(o.Progress, info.Size, defaultProgressStep)
	if info.Size == 0 {
		tracker.finish()
		return info, nil
	}

	if info.Size <= o.PartSize || o.Concurrency == 1 {
		if derr := downloadSingleStream(ctx, fsys, cleanPath, info.Size, dst, tracker); derr != nil {
			return nil, derr
		}
		tracker.finish()
		return info, nil
	}

	if derr := downloadParts(ctx, fsys, cleanPath, info, o.PartSize, o.Concurrency, dst, nil, nil, tracker); derr != nil {
		return nil, derr
	}
	tracker.finish()
	return info, nil
}

// DownloadToFile 并发分片下载到本地文件：
//   - 自动创建不存在的父目录；
//   - 未开启 WithResume（默认）时写入同目录唯一临时文件并原子 Rename，失败自动清理；
//   - 开启 WithResume(true) 且远端提供 ETag 时，在同目录维护 .fsdownload 与 .fsdownload.meta，
//     每片完成先 Sync 数据文件再原子更新 .meta，支持崩溃/中断续传；远端 ETag 为空或变化时自动全量重下。
func DownloadToFile(ctx context.Context, fsys FS, p, localPath string, opts ...DownloadOption) (*ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fsys == nil || strings.TrimSpace(localPath) == "" {
		return nil, fmt.Errorf("fs: invalid FS or localPath in DownloadToFile: %w", ErrInvalidArgument)
	}
	cleanPath, err := CleanPath(p)
	if err != nil || cleanPath == "" {
		return nil, WrapPathError("download", p, ErrInvalidPath)
	}

	dir := filepath.Dir(localPath)
	if err = os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}

	o := ApplyDownloadOptions(opts...)
	if !o.Resume {
		return downloadToFileAtomic(ctx, fsys, cleanPath, localPath, opts...)
	}

	info, err := fsys.Stat(ctx, cleanPath)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, WrapPathError("download", p, ErrNotFound)
	}
	if info.IsDir {
		return nil, WrapPathError("download", p, ErrIsDir)
	}

	// 远端无 ETag 或 0 字节文件无法安全校验续传，直接回退原子全量下载
	if info.ETag == "" || info.Size == 0 {
		return downloadToFileAtomic(ctx, fsys, cleanPath, localPath, opts...)
	}

	dataPath := localPath + ".fsdownload"
	metaPath := localPath + ".fsdownload.meta"

	meta, reusable := loadReusableMeta(metaPath, dataPath, info, o.PartSize)
	var dataFile *os.File
	if reusable {
		dataFile, err = os.OpenFile(dataPath, os.O_RDWR, 0644)
		if err != nil {
			reusable = false
		}
	}
	if !reusable {
		meta = &downloadMeta{
			ETag:      info.ETag,
			Size:      info.Size,
			PartSize:  o.PartSize,
			Completed: make(map[int]bool),
		}
		dataFile, err = os.OpenFile(dataPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
		if err != nil {
			return nil, err
		}
		if err = dataFile.Truncate(info.Size); err != nil {
			_ = dataFile.Close()
			return nil, err
		}
		if err = saveDownloadMetaAtomic(metaPath, meta); err != nil {
			_ = dataFile.Close()
			return nil, err
		}
	}

	tracker := newProgressTracker(o.Progress, info.Size, defaultProgressStep)
	if len(meta.Completed) > 0 {
		var doneBytes int64
		numParts := int((info.Size + o.PartSize - 1) / o.PartSize)
		for idx := range numParts {
			if meta.Completed[idx] {
				start := int64(idx) * o.PartSize
				partLen := o.PartSize
				if start+partLen > info.Size {
					partLen = info.Size - start
				}
				doneBytes += partLen
			}
		}
		tracker.add(doneBytes)
	}

	// 复制初始已完成分片快照供 dispatcher 只读遍历，避免与 worker 回调写 meta.Completed 产生并发竞态
	initialCompleted := make(map[int]bool, len(meta.Completed))
	for k, v := range meta.Completed {
		initialCompleted[k] = v
	}

	var metaMu sync.Mutex
	onPartDone := func(partIdx int) error {
		if serr := dataFile.Sync(); serr != nil {
			return serr
		}
		metaMu.Lock()
		defer metaMu.Unlock()
		meta.Completed[partIdx] = true
		return saveDownloadMetaAtomic(metaPath, meta)
	}

	derr := downloadParts(ctx, fsys, cleanPath, info, o.PartSize, o.Concurrency, dataFile, initialCompleted, onPartDone, tracker)
	if derr != nil {
		_ = dataFile.Close()
		return nil, derr
	}
	if err = dataFile.Sync(); err != nil {
		_ = dataFile.Close()
		return nil, err
	}
	if err = dataFile.Close(); err != nil {
		return nil, err
	}
	if err = os.Rename(dataPath, localPath); err != nil {
		return nil, err
	}
	_ = os.Remove(metaPath)
	tracker.finish()
	return info, nil
}

func downloadToFileAtomic(ctx context.Context, fsys FS, cleanPath, localPath string, opts ...DownloadOption) (*ObjectInfo, error) {
	dir := filepath.Dir(localPath)
	tmp, err := os.CreateTemp(dir, filepath.Base(localPath)+".*.tmp")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	info, err := Download(ctx, fsys, cleanPath, tmp, opts...)
	if err != nil {
		cleanup()
		return nil, err
	}
	if err = tmp.Chmod(0644); err != nil {
		cleanup()
		return nil, err
	}
	if err = tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	if err = os.Rename(tmpPath, localPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	return info, nil
}

func downloadSingleStream(ctx context.Context, fsys FS, cleanPath string, expectedSize int64, dst io.WriterAt, tracker *progressTracker) error {
	rc, err := fsys.Get(ctx, cleanPath)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	written, err := copyStreamToWriterAt(ctx, rc, dst, 0, expectedSize, tracker)
	if err != nil {
		return err
	}
	if written < expectedSize {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func downloadParts(
	ctx context.Context,
	fsys FS,
	cleanPath string,
	info *ObjectInfo,
	partSize int64,
	concurrency int,
	dst io.WriterAt,
	completed map[int]bool,
	onPartDone func(partIdx int) error,
	tracker *progressTracker,
) error {
	numParts := int((info.Size + partSize - 1) / partSize)
	if concurrency > numParts {
		concurrency = numParts
	}
	if concurrency < 1 {
		concurrency = 1
	}

	partCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type rangeJob struct {
		index  int
		offset int64
		length int64
	}

	jobs := make(chan rangeJob)
	var (
		wg        sync.WaitGroup
		errMu     sync.Mutex
		firstErr  error
		recordErr = func(e error) {
			errMu.Lock()
			if firstErr == nil {
				firstErr = e
				cancel()
			}
			errMu.Unlock()
		}
	)

	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bufPtr := downloadBufPool.Get().(*[]byte)
			defer downloadBufPool.Put(bufPtr)
			buf := *bufPtr
			for job := range jobs {
				if partCtx.Err() != nil {
					continue
				}
				if perr := fetchRangePart(partCtx, fsys, cleanPath, job.offset, job.length, dst, buf, tracker); perr != nil {
					recordErr(perr)
					continue
				}
				if onPartDone != nil {
					if cerr := onPartDone(job.index); cerr != nil {
						recordErr(cerr)
					}
				}
			}
		}()
	}

dispatchLoop:
	for idx := range numParts {
		if completed[idx] {
			continue
		}
		start := int64(idx) * partSize
		length := partSize
		if start+length > info.Size {
			length = info.Size - start
		}
		select {
		case jobs <- rangeJob{index: idx, offset: start, length: length}:
		case <-partCtx.Done():
			break dispatchLoop
		}
	}
	close(jobs)
	wg.Wait()

	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 多片并发下载完成后，复核远端 ETag 与 Size 未发生变更
	if numParts > 1 && info.ETag != "" {
		postInfo, err := fsys.Stat(ctx, cleanPath)
		if err != nil {
			return err
		}
		if postInfo == nil || postInfo.ETag != info.ETag || postInfo.Size != info.Size {
			gotETag := ""
			if postInfo != nil {
				gotETag = postInfo.ETag
			}
			return WrapPathError("download", cleanPath,
				fmt.Errorf("remote object changed during download (etag %q -> %q): %w", info.ETag, gotETag, ErrInvalidArgument))
		}
	}
	return nil
}

func fetchRangePart(
	ctx context.Context,
	fsys FS,
	cleanPath string,
	offset, length int64,
	dst io.WriterAt,
	buf []byte,
	tracker *progressTracker,
) error {
	rc, err := fsys.Get(ctx, cleanPath, WithRange(offset, length))
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	written, err := copyStreamToWriterAtBuf(ctx, rc, dst, offset, length, buf, tracker)
	if err != nil {
		return err
	}
	if written < length {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func copyStreamToWriterAt(ctx context.Context, r io.Reader, dst io.WriterAt, baseOffset, maxBytes int64, tracker *progressTracker) (int64, error) {
	bufPtr := downloadBufPool.Get().(*[]byte)
	defer downloadBufPool.Put(bufPtr)
	return copyStreamToWriterAtBuf(ctx, r, dst, baseOffset, maxBytes, *bufPtr, tracker)
}

func copyStreamToWriterAtBuf(ctx context.Context, r io.Reader, dst io.WriterAt, baseOffset, maxBytes int64, buf []byte, tracker *progressTracker) (int64, error) {
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			if written+int64(n) > maxBytes {
				return written, fmt.Errorf("fs: download stream exceeded expected %d bytes: %w", maxBytes, ErrInvalidArgument)
			}
			if _, werr := dst.WriteAt(buf[:n], baseOffset+written); werr != nil {
				return written, werr
			}
			written += int64(n)
			tracker.add(int64(n))
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return written, nil
			}
			return written, rerr
		}
	}
}

func loadReusableMeta(metaPath, dataPath string, info *ObjectInfo, partSize int64) (*downloadMeta, bool) {
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, false
	}
	var m downloadMeta
	if err = json.Unmarshal(raw, &m); err != nil {
		return nil, false
	}
	if m.ETag != info.ETag || m.Size != info.Size || m.PartSize != partSize {
		return nil, false
	}
	st, err := os.Stat(dataPath)
	if err != nil || st.IsDir() || st.Size() != info.Size {
		return nil, false
	}
	if m.Completed == nil {
		m.Completed = make(map[int]bool)
	}
	return &m, true
}

func saveDownloadMetaAtomic(metaPath string, meta *downloadMeta) error {
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(metaPath), filepath.Base(metaPath)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err = tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err = tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err = os.Rename(tmpPath, metaPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
