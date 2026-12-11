package txcos

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/goairix/fs/v2"
	"github.com/tencentyun/cos-go-sdk-v5"
)

func cosErrorInfo(err error) (int, string, bool) {
	var ce *cos.ErrorResponse
	if errors.As(err, &ce) && ce != nil {
		status := 0
		if ce.Response != nil {
			status = ce.Response.StatusCode
		}
		return status, ce.Code, true
	}
	return 0, "", false
}

func isHTTPStatus(err error, status int) bool {
	code, _, ok := cosErrorInfo(err)
	return ok && code == status
}

func mapError(op, p string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if status, code, ok := cosErrorInfo(err); ok {
		switch status {
		case http.StatusNotFound:
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrNotFound, err))
		case http.StatusForbidden, http.StatusUnauthorized:
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrPermission, err))
		case http.StatusRequestedRangeNotSatisfiable:
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrInvalidRange, err))
		case http.StatusConflict:
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrAlreadyExists, err))
		}
		switch strings.ToLower(code) {
		case "nosuchkey", "nosuchupload", "nosuchbucket", "notfound":
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrNotFound, err))
		case "accessdenied", "invalidaccesskeyid", "signaturedoesnotmatch":
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrPermission, err))
		case "invalidrange":
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrInvalidRange, err))
		}
	}
	return fs.WrapPathError(op, p, err)
}
