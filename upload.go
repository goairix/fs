package fs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sort"
	"sync"
)

// ComputePartSize 计算满足对象存储分片数上限（MaxMultipartParts）的分片大小。
func ComputePartSize(requested, totalSize int64) int64 {
	partSize := requested
	if partSize < MinPartSize {
		partSize = MinPartSize
	}
	if totalSize > 0 && totalSize/partSize >= MaxMultipartParts {
		needed := (totalSize + MaxMultipartParts - 1) / MaxMultipartParts
		// 向上对齐到 1 MiB 边界，保持分片大小规整
		const mib = 1 << 20
		aligned := ((needed + mib - 1) / mib) * mib
		if aligned > partSize {
			partSize = aligned
		}
	}
	return partSize
}

// Upload 通用流式上传器：
//   - 先读满首个分片：若已到 EOF 则以精确 Content-Length 调用 fsys.Put；
//   - 若超过一个分片且驱动实现了 MultipartUploader，则按 Concurrency 并发分片上传，
//     任一环节失败时自动 AbortMultipart；
//   - 内存占用上限约为 PartSize * (Concurrency + 1)。
func Upload(ctx context.Context, fsys FS, p string, r io.Reader, opts ...UploadOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil {
		r = bytes.NewReader(nil)
	}
	o := ApplyUploadOptions(opts...)
	partSize := ComputePartSize(o.PartSize, o.ContentLength)
	tracker := newProgressTracker(o.Progress, o.ContentLength, 0)

	putOptsFrom := func(length int64) []PutOption {
		var po []PutOption
		if o.ContentType != "" {
			po = append(po, WithContentType(o.ContentType))
		}
		if o.ContentDisposition != "" {
			po = append(po, WithContentDisposition(o.ContentDisposition))
		}
		if o.CacheControl != "" {
			po = append(po, WithCacheControl(o.CacheControl))
		}
		if o.Metadata != nil {
			po = append(po, WithMetadata(o.Metadata))
		}
		if o.FileMode != 0 {
			po = append(po, WithFileMode(o.FileMode))
		}
		if o.StorageClass != "" {
			po = append(po, WithStorageClass(o.StorageClass))
		}
		if length >= 0 {
			po = append(po, WithContentLength(length))
		}
		return po
	}

	// 快速路径：调用方已提供精确长度且不超过单分片，直接零缓冲流式透传 Put
	if o.ContentLength >= 0 && o.ContentLength <= partSize {
		if err := fsys.Put(ctx, p, r, putOptsFrom(o.ContentLength)...); err != nil {
			return err
		}
		tracker.add(o.ContentLength)
		tracker.finish()
		return nil
	}

	// 读取最多 partSize 字节（绝不读 partSize+1，避免 bytes.Buffer 为多出的 1 字节从 8 MiB 倍增到 16 MiB）
	var firstBytes []byte
	if o.ContentLength > partSize {
		// 已知超过单分片：直接精确分配 partSize，零重分配
		buf := make([]byte, partSize)
		rn, rerr := io.ReadFull(r, buf)
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			return rerr
		}
		firstBytes = buf[:rn]
	} else {
		// 未知长度：按需增长读取，上限精确为 partSize，小流不预分配 8 MiB
		var firstBuf bytes.Buffer
		if _, err := io.Copy(&firstBuf, io.LimitReader(r, partSize)); err != nil {
			return err
		}
		firstBytes = firstBuf.Bytes()
	}

	// 未读满一整片：已到 EOF，带精确 Content-Length 单次 Put 即可完成
	if int64(len(firstBytes)) < partSize {
		n := int64(len(firstBytes))
		if err := fsys.Put(ctx, p, bytes.NewReader(firstBytes), putOptsFrom(n)...); err != nil {
			return err
		}
		tracker.add(n)
		tracker.finish()
		return nil
	}

	// 恰好读满 partSize：单独探测 1 字节判断是否还有后续数据
	var peek [1]byte
	pn, perr := io.ReadFull(r, peek[:])
	if perr != nil && !errors.Is(perr, io.EOF) && !errors.Is(perr, io.ErrUnexpectedEOF) {
		return perr
	}
	if pn == 0 {
		n := int64(len(firstBytes))
		if err := fsys.Put(ctx, p, bytes.NewReader(firstBytes), putOptsFrom(n)...); err != nil {
			return err
		}
		tracker.add(n)
		tracker.finish()
		return nil
	}

	part1Data := firstBytes

	uploader, ok := AsMultipartUploader(fsys)
	if !ok {
		rest := r
		var extraCount int64
		if tracker != nil && o.ContentLength < 0 {
			rest = &byteCounterReader{r: r, n: &extraCount}
		}
		combined := io.MultiReader(bytes.NewReader(firstBytes), bytes.NewReader(peek[:]), rest)
		if err := fsys.Put(ctx, p, combined, putOptsFrom(o.ContentLength)...); err != nil {
			return err
		}
		if o.ContentLength >= 0 {
			tracker.add(o.ContentLength)
		} else {
			tracker.add(int64(len(firstBytes)) + int64(pn) + extraCount)
		}
		tracker.finish()
		return nil
	}

	var initOpts []MultipartInitOption
	if o.ContentType != "" {
		initOpts = append(initOpts, WithContentType(o.ContentType))
	}
	if o.ContentDisposition != "" {
		initOpts = append(initOpts, WithContentDisposition(o.ContentDisposition))
	}
	if o.CacheControl != "" {
		initOpts = append(initOpts, WithCacheControl(o.CacheControl))
	}
	if o.Metadata != nil {
		initOpts = append(initOpts, WithMetadata(o.Metadata))
	}
	if o.StorageClass != "" {
		initOpts = append(initOpts, WithStorageClass(o.StorageClass))
	}

	uploadID, err := uploader.InitMultipart(ctx, p, initOpts...)
	if err != nil {
		return err
	}

	abort := func() {
		_ = uploader.AbortMultipart(context.WithoutCancel(ctx), p, uploadID)
	}

	partCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	pool := &sync.Pool{
		New: func() any {
			b := make([]byte, partSize)
			return &b
		},
	}

	type partJob struct {
		partNum int
		bufPtr  *[]byte
		size    int
		pooled  bool
	}

	jobs := make(chan partJob)
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		parts     []MultipartPart
		firstErr  error
		recordErr = func(e error) {
			mu.Lock()
			if firstErr == nil {
				firstErr = e
				cancel()
			}
			mu.Unlock()
		}
	)

	workers := o.Concurrency
	if workers < 1 {
		workers = 1
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				buf := *job.bufPtr
				part, uerr := uploader.UploadPart(partCtx, p, uploadID, job.partNum, bytes.NewReader(buf[:job.size]), int64(job.size))
				if job.pooled {
					pool.Put(job.bufPtr)
				}
				if uerr != nil {
					recordErr(uerr)
					continue
				}
				mu.Lock()
				parts = append(parts, part)
				mu.Unlock()
				tracker.add(int64(job.size))
			}
		}()
	}

	dispatch := func(job partJob) bool {
		select {
		case jobs <- job:
			return true
		case <-partCtx.Done():
			if job.pooled {
				pool.Put(job.bufPtr)
			}
			return false
		}
	}

	// 投递第 1 片（来自 firstBuf，不归还 sync.Pool）
	p1 := part1Data
	if dispatch(partJob{partNum: 1, bufPtr: &p1, size: len(part1Data), pooled: false}) {
		rest := io.MultiReader(bytes.NewReader(peek[:]), r)
		for partNum := 2; ; partNum++ {
			if partNum > MaxMultipartParts {
				recordErr(ErrTooLarge)
				break
			}
			if partCtx.Err() != nil {
				break
			}
			bufPtr := pool.Get().(*[]byte)
			buf := *bufPtr
			rn, rerr := io.ReadFull(rest, buf)
			if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
				pool.Put(bufPtr)
				recordErr(rerr)
				break
			}
			if rn > 0 {
				if !dispatch(partJob{partNum: partNum, bufPtr: bufPtr, size: rn, pooled: true}) {
					break
				}
			} else {
				pool.Put(bufPtr)
			}
			if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
				break
			}
		}
	}

	close(jobs)
	wg.Wait()

	if firstErr != nil {
		abort()
		return firstErr
	}
	if err = ctx.Err(); err != nil {
		abort()
		return err
	}

	sort.Slice(parts, func(i, j int) bool {
		return parts[i].PartNumber < parts[j].PartNumber
	})
	if err = uploader.CompleteMultipart(ctx, p, uploadID, parts); err != nil {
		abort()
		return err
	}
	tracker.finish()
	return nil
}
