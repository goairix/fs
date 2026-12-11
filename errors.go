package fs

import (
	"errors"
	"fmt"
	iofs "io/fs"
)

// 标准哨兵错误，所有驱动应将底层错误包装至对应哨兵以支持 errors.Is 跨驱动判断。
var (
	ErrNotFound        = iofs.ErrNotExist
	ErrAlreadyExists   = iofs.ErrExist
	ErrPermission      = iofs.ErrPermission
	ErrInvalidPath     = fmt.Errorf("fs: invalid path: %w", iofs.ErrInvalid)
	ErrInvalidArgument = fmt.Errorf("fs: invalid argument: %w", iofs.ErrInvalid)
	ErrInvalidRange    = errors.New("fs: invalid byte range")
	ErrUnsupported     = errors.ErrUnsupported
	ErrIsDir           = errors.New("fs: is a directory")
	ErrNotDir          = errors.New("fs: not a directory")
	ErrTooLarge        = errors.New("fs: object too large for operation")
)

// PathError 记录一次带操作名和逻辑路径的错误。
type PathError struct {
	Op   string
	Path string
	Err  error
}

func (e *PathError) Error() string {
	if e.Path == "" {
		return fmt.Sprintf("fs %s: %v", e.Op, e.Err)
	}
	return fmt.Sprintf("fs %s %q: %v", e.Op, e.Path, e.Err)
}

func (e *PathError) Unwrap() error {
	return e.Err
}

// WrapPathError 构造带操作名和逻辑路径的 *PathError；err 为 nil 时返回 nil。
func WrapPathError(op, p string, err error) error {
	if err == nil {
		return nil
	}
	return &PathError{Op: op, Path: p, Err: err}
}
