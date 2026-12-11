package minio

import (
	"fmt"
	"net/http"

	"github.com/goairix/fs/v2"
	"github.com/minio/minio-go/v7"
)

func mapError(op, p string, err error) error {
	if err == nil {
		return nil
	}
	resp := minio.ToErrorResponse(err)
	switch resp.Code {
	case "NoSuchKey", "NoSuchUpload", "NoSuchBucket", "NotFound":
		return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrNotFound, err))
	case "AccessDenied", "Forbidden":
		return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrPermission, err))
	case "InvalidRange", "RequestedRangeNotSatisfiable":
		return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrInvalidRange, err))
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrNotFound, err))
	case http.StatusForbidden:
		return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrPermission, err))
	case http.StatusRequestedRangeNotSatisfiable:
		return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrInvalidRange, err))
	}
	return fs.WrapPathError(op, p, err)
}

func isStatusOrCode(err error, status int, codes ...string) bool {
	if err == nil {
		return false
	}
	resp := minio.ToErrorResponse(err)
	if resp.StatusCode == status {
		return true
	}
	for _, c := range codes {
		if resp.Code == c {
			return true
		}
	}
	return false
}
