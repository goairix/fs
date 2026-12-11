package alioss

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/goairix/fs/v2"
)

func serviceStatusAndCode(err error) (int, string, bool) {
	var se *oss.ServiceError
	if errors.As(err, &se) {
		return se.StatusCode, se.Code, true
	}
	return 0, "", false
}

func isHTTPStatus(err error, status int) bool {
	code, _, ok := serviceStatusAndCode(err)
	return ok && code == status
}

func mapError(op, p string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if status, code, ok := serviceStatusAndCode(err); ok {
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
		case "filealreadyexists", "bucketalreadyexists":
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrAlreadyExists, err))
		}
	}
	return fs.WrapPathError(op, p, err)
}
