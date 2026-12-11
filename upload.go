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
		if length >= 0 {
			po = append(po, WithContentLength(length))
		}
		return po
	}

	firstBuf := make([]byte, partSize)
	n, readErr := io.ReadFull(r, firstBuf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return readErr
	}

	// 读取到了末尾：单次 Put 即可完成
	if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
		return fsys.Put(ctx, p, bytes.NewReader(firstBuf[:n]), putOptsFrom(int64(n))...)
	}

	// 刚好读满 partSize，再试探 1 字节确认是否真的还有后续数据
	var peek [1]byte
	pn, peekErr := io.ReadFull(r, peek[:])
	if peekErr != nil && !errors.Is(peekErr, io.EOF) && !errors.Is(peekErr, io.ErrUnexpectedEOF) {
		return peekErr
	}
	if pn == 0 {
		return fsys.Put(ctx, p, bytes.NewReader(firstBuf[:n]), putOptsFrom(int64(n))...)
	}

	uploader, ok := AsMultipartUploader(fsys)
	if !ok {
		combined := io.MultiReader(bytes.NewReader(firstBuf[:n]), bytes.NewReader(peek[:pn]), r)
		return fsys.Put(ctx, p, combined, putOptsFrom(o.ContentLength)...)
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
				pool.Put(job.bufPtr)
				if uerr != nil {
					recordErr(uerr)
					continue
				}
				mu.Lock()
				parts = append(parts, part)
				mu.Unlock()
			}
		}()
	}

	dispatch := func(job partJob) bool {
		select {
		case jobs <- job:
			return true
		case <-partCtx.Done():
			pool.Put(job.bufPtr)
			return false
		}
	}

	// 投递第 1 片
	p1 := firstBuf
	if dispatch(partJob{partNum: 1, bufPtr: &p1, size: n}) {
		rest := io.MultiReader(bytes.NewReader(peek[:pn]), r)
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
				if !dispatch(partJob{partNum: partNum, bufPtr: bufPtr, size: rn}) {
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
	return nil
}
