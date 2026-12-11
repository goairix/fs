package minio

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/goairix/fs/v2"
)

var (
	_ fs.URLResolver = (*Driver)(nil)
	_ fs.URLSigner   = (*Driver)(nil)
)

func (d *Driver) endpointURL() string {
	scheme := "http"
	if d.config.UseSSL {
		scheme = "https"
	}
	host := strings.TrimRight(d.config.Endpoint, "/")
	if strings.Contains(host, "://") {
		if u, err := url.Parse(host); err == nil && u.Host != "" {
			host = u.Host
			if u.Scheme != "" {
				scheme = u.Scheme
			}
		}
	}
	return fmt.Sprintf("%s://%s/%s", scheme, host, d.config.BucketName)
}

func replaceOriginWithCDN(rawURL, cdnDomain, bucket string) (string, error) {
	if cdnDomain == "" {
		return rawURL, nil
	}
	cdn, err := url.Parse(strings.TrimRight(cdnDomain, "/"))
	if err != nil || cdn.Scheme == "" || cdn.Host == "" {
		return "", fmt.Errorf("minio: invalid CDN domain %q: %w", cdnDomain, fs.ErrInvalidArgument)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.Scheme = cdn.Scheme
	u.Host = cdn.Host
	if bucket != "" {
		prefix := "/" + bucket
		if strings.HasPrefix(u.Path, prefix+"/") {
			u.Path = strings.TrimPrefix(u.Path, prefix)
		}
	}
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
	base := d.endpointURL()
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
	reqParams := make(url.Values)
	if o.ContentDisposition != "" {
		reqParams.Set("response-content-disposition", o.ContentDisposition)
	}
	if o.ContentType != "" {
		reqParams.Set("response-content-type", o.ContentType)
	}
	u, err := d.client.PresignedGetObject(ctx, d.config.BucketName, key, o.Expires, reqParams)
	if err != nil {
		return "", mapError("sign_get_url", p, err)
	}
	if u == nil {
		return "", fs.WrapPathError("sign_get_url", p, fmt.Errorf("minio: empty presign url"))
	}
	return replaceOriginWithCDN(u.String(), o.CDNDomain, d.config.BucketName)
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
	u, err := d.client.PresignedPutObject(ctx, d.config.BucketName, key, o.Expires)
	if err != nil {
		return "", mapError("sign_put_url", p, err)
	}
	if u == nil {
		return "", fs.WrapPathError("sign_put_url", p, fmt.Errorf("minio: empty presign url"))
	}
	return u.String(), nil
}

func (d *Driver) ParsePath(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("minio: invalid url %q: %w", rawURL, fs.ErrInvalidArgument)
	}
	rawPath := strings.TrimPrefix(u.Path, "/")
	if d.config.BucketName != "" {
		if rawPath == d.config.BucketName {
			rawPath = ""
		} else if strings.HasPrefix(rawPath, d.config.BucketName+"/") {
			rawPath = strings.TrimPrefix(rawPath, d.config.BucketName+"/")
		}
	}
	logical, ok := d.scope.FromBackend(rawPath)
	if !ok {
		return "", fmt.Errorf("minio: url %q outside SubPath scope: %w", rawURL, fs.ErrInvalidArgument)
	}
	return logical, nil
}
