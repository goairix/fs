package fs

import (
	"context"
	"iter"
)

// IterList 自动翻页迭代目录内容，支持提前 break 退出且不再请求后续页。
func IterList(ctx context.Context, fsys FS, dir string, opts ...ListOption) iter.Seq2[ObjectInfo, error] {
	return func(yield func(ObjectInfo, error) bool) {
		base := ApplyListOptions(opts...)
		cursor := base.Cursor
		for {
			if err := ctx.Err(); err != nil {
				yield(ObjectInfo{}, err)
				return
			}
			pageOpts := []ListOption{
				WithLimit(base.Limit),
				WithRecursive(base.Recursive),
			}
			if cursor != "" {
				pageOpts = append(pageOpts, WithCursor(cursor))
			}
			res, err := fsys.List(ctx, dir, pageOpts...)
			if err != nil {
				yield(ObjectInfo{}, err)
				return
			}
			if res == nil {
				return
			}
			for _, item := range res.Items {
				if !yield(item, nil) {
					return
				}
			}
			if !res.HasMore || res.NextCursor == "" || res.NextCursor == cursor {
				return
			}
			cursor = res.NextCursor
		}
	}
}

// Walk 递归遍历 dir 下的所有文件并调用 fn；若 fn 返回非 nil 错误则立即中止并返回该错误。
func Walk(ctx context.Context, fsys FS, dir string, fn func(ObjectInfo) error) error {
	for item, err := range IterList(ctx, fsys, dir, WithRecursive(true)) {
		if err != nil {
			return err
		}
		if err = fn(item); err != nil {
			return err
		}
	}
	return nil
}
