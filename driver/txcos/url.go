package txcos

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/goairix/fs/v2"
	"github.com/tencentyun/cos-go-sdk-v5"
)

var (
	_ fs.URLResolver = (*Driver)(nil)
	_ fs.URLSigner   = (*Driver)(nil)
)

func replaceOriginWithCDN(rawURL, cdnDomain string) (string, error) {
	if cdnDomain == "" {
		return rawURL, nil
	}
	cdn, err := url.Parse(strings.TrimRight(cdnDomain, "/"))
	if err != nil || cdn.Scheme == "" || cdn.Host == "" {
		return "", fmt.Errorf("txcos: invalid CDN domain %q: %w", cdnDomain, fs.ErrInvalidArgument)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.Scheme = cdn.Scheme
	u.Host = cdn.Host
	if cdn.Path != "" && cdn.Path != "/" {
		u.Path = strings.TrimRight(cdn.Path, "/") + "/" + strings.TrimLeft(u.Path, "/")
	}
	return u.String(), nil
}

func (d *Driver) URL(ctx context.Context, p string, opts ...fs.URLOption) (string, error) {
	if d.config.AccessMode == fs.Private {
		return d.SignGetURL(ctx, p, opts...)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := d.checkOpen("url", p); err != nil {
		return "", err
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return "", fs.WrapPathError("url", p, err)
	}
	o := fs.ApplyURLOptions(opts...)
	base := strings.TrimRight(d.bucketURL.String(), "/")
	if o.CDNDomain != "" {
		base = strings.TrimRight(o.CDNDomain, "/")
	}
	if key == "" {
		return base, nil
	}
	return base + "/" + escapePathSegments(key), nil
}

func (d *Driver) SignGetURL(ctx context.Context, p string, opts ...fs.URLOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := d.checkOpen("sign_get_url", p); err != nil {
		return "", err
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return "", fs.WrapPathError("sign_get_url", p, err)
	}
	o := fs.ApplyURLOptions(opts...)

	q := url.Values{}
	if o.ContentDisposition != "" {
		q.Set("response-content-disposition", o.ContentDisposition)
	}
	if o.ContentType != "" {
		q.Set("response-content-type", o.ContentType)
	}
	if d.config.SessionToken != "" {
		q.Set("x-cos-security-token", d.config.SessionToken)
	}
	var presignOpt *cos.PresignedURLOptions
	if len(q) > 0 {
		presignOpt = &cos.PresignedURLOptions{Query: &q}
	}

	u, err := d.client.Object.GetPresignedURL(ctx, http.MethodGet, key, d.config.SecretID, d.config.SecretKey, o.Expires, presignOpt)
	if err != nil {
		return "", mapError("sign_get_url", p, err)
	}
	if u == nil {
		return "", fs.WrapPathError("sign_get_url", p, fmt.Errorf("txcos: empty presign url"))
	}
	return replaceOriginWithCDN(u.String(), o.CDNDomain)
}

func (d *Driver) SignPutURL(ctx context.Context, p string, opts ...fs.URLOption) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := d.checkOpen("sign_put_url", p); err != nil {
		return "", err
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return "", fs.WrapPathError("sign_put_url", p, err)
	}
	o := fs.ApplyURLOptions(opts...)

	h := http.Header{}
	if o.ContentType != "" {
		h.Set("Content-Type", o.ContentType)
	}
	if o.ContentDisposition != "" {
		h.Set("Content-Disposition", o.ContentDisposition)
	}
	q := url.Values{}
	if d.config.SessionToken != "" {
		q.Set("x-cos-security-token", d.config.SessionToken)
	}
	var presignOpt *cos.PresignedURLOptions
	if len(h) > 0 || len(q) > 0 {
		presignOpt = &cos.PresignedURLOptions{}
		if len(h) > 0 {
			presignOpt.Header = &h
		}
		if len(q) > 0 {
			presignOpt.Query = &q
		}
	}

	u, err := d.client.Object.GetPresignedURL(ctx, http.MethodPut, key, d.config.SecretID, d.config.SecretKey, o.Expires, presignOpt)
	if err != nil {
		return "", mapError("sign_put_url", p, err)
	}
	if u == nil {
		return "", fs.WrapPathError("sign_put_url", p, fmt.Errorf("txcos: empty presign url"))
	}
	return u.String(), nil
}

func (d *Driver) ParsePath(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("txcos: invalid url %q: %w", rawURL, fs.ErrInvalidArgument)
	}
	rawPath := strings.TrimPrefix(u.Path, "/")
	basePath := strings.Trim(d.bucketURL.Path, "/")
	if basePath != "" {
		if rawPath == basePath {
			rawPath = ""
		} else if strings.HasPrefix(rawPath, basePath+"/") {
			rawPath = strings.TrimPrefix(rawPath, basePath+"/")
		}
	}
	logical, ok := d.scope.FromBackend(rawPath)
	if !ok {
		return "", fmt.Errorf("txcos: url %q outside SubPath scope: %w", rawURL, fs.ErrInvalidArgument)
	}
	return logical, nil
}
