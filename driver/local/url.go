package local

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/goairix/fs/v2"
)

// localWithURL 仅在配置了 BaseURL 时返回，向调用方暴露 URLResolver 能力。
type localWithURL struct {
	*localFS
	baseURL  string
	basePath string
}

var _ fs.URLResolver = (*localWithURL)(nil)

func (u *localWithURL) URL(ctx context.Context, p string, opts ...fs.URLOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := u.checkOpen("url", p); err != nil {
		return "", err
	}
	key, _, err := u.resolveUserPath("url", p, true)
	if err != nil {
		return "", err
	}
	o := fs.ApplyURLOptions(opts...)
	base := u.baseURL
	if o.CDNDomain != "" {
		base = strings.TrimRight(o.CDNDomain, "/")
	}
	if key == "" {
		return base, nil
	}
	return base + "/" + key, nil
}

func (u *localWithURL) ParsePath(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("local: invalid url %q: %w", rawURL, fs.ErrInvalidArgument)
	}
	rawPath := strings.TrimPrefix(parsed.Path, "/")
	if u.basePath != "" {
		if rawPath == u.basePath {
			rawPath = ""
		} else if strings.HasPrefix(rawPath, u.basePath+"/") {
			rawPath = strings.TrimPrefix(rawPath, u.basePath+"/")
		}
	}
	logical, ok := u.scope.FromBackend(rawPath)
	if !ok {
		return "", fmt.Errorf("local: url %q outside SubPath scope: %w", rawURL, fs.ErrInvalidArgument)
	}
	return logical, nil
}
