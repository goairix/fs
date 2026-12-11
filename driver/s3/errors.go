package s3

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/goairix/fs/v2"
)

func mapError(op, p string, err error) error {
	if err == nil {
		return nil
	}
	var notFound *types.NotFound
	var noSuchKey *types.NoSuchKey
	if errors.As(err, &notFound) || errors.As(err, &noSuchKey) {
		return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrNotFound, err))
	}

	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "NoSuchUpload", "NoSuchBucket", "404":
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrNotFound, err))
		case "AccessDenied", "Forbidden", "403":
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrPermission, err))
		case "InvalidRange", "RequestedRangeNotSatisfiable", "416":
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrInvalidRange, err))
		}
	}

	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.Response != nil {
		switch respErr.HTTPStatusCode() {
		case http.StatusNotFound:
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrNotFound, err))
		case http.StatusForbidden:
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrPermission, err))
		case http.StatusRequestedRangeNotSatisfiable:
			return fs.WrapPathError(op, p, fmt.Errorf("%w: %w", fs.ErrInvalidRange, err))
		}
	}

	return fs.WrapPathError(op, p, err)
}

func isHTTPStatus(err error, code int) bool {
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.Response != nil && respErr.HTTPStatusCode() == code {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch code {
		case http.StatusNotFound:
			c := apiErr.ErrorCode()
			return c == "NoSuchKey" || c == "NotFound" || c == "404"
		case http.StatusRequestedRangeNotSatisfiable:
			c := apiErr.ErrorCode()
			return c == "InvalidRange" || c == "RequestedRangeNotSatisfiable" || c == "416"
		}
	}
	if code == http.StatusNotFound {
		var notFound *types.NotFound
		var noSuchKey *types.NoSuchKey
		return errors.As(err, &notFound) || errors.As(err, &noSuchKey)
	}
	return false
}
