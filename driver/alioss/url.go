package alioss

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/goairix/fs/v2"
)

var (
	_ fs.URLResolver = (*Driver)(nil)
	_ fs.URLSigner   = (*Driver)(nil)
)

func (d *Driver) endpointURL() string {
	raw := strings.TrimRight(d.config.Endpoint, "/")
	if raw == "" {
		raw = fmt.Sprintf("oss-%s.aliyuncs.com", d.config.Region)
	}
	scheme := "https"
	host := raw
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			host = u.Host
			if u.Scheme != "" {
				scheme = u.Scheme
			}
		}
	}
	if d.config.UsePathStyle {
		return fmt.Sprintf("%s://%s/%s", scheme, host, d.config.BucketName)
	}
	return fmt.Sprintf("%s://%s.%s", scheme, d.config.BucketName, host)
}

func replaceOriginWithCDN(rawURL, cdnDomain string, usePathStyle bool, bucket string) (string, error) {
	if cdnDomain == "" {
		return rawURL, nil
	}
	cdn, err := url.Parse(strings.TrimRight(cdnDomain, "/"))
	if err != nil || cdn.Scheme == "" || cdn.Host == "" {
		return "", fmt.Errorf("alioss: invalid CDN domain %q: %w", cdnDomain, fs.ErrInvalidArgument)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.Scheme = cdn.Scheme
	u.Host = cdn.Host
	if usePathStyle && bucket != "" {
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
	req := &oss.GetObjectRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(key),
	}
	if o.ContentDisposition != "" {
		req.ResponseContentDisposition = oss.Ptr(o.ContentDisposition)
	}
	if o.ContentType != "" {
		req.ResponseContentType = oss.Ptr(o.ContentType)
	}

	res, err := d.client.Presign(ctx, req, oss.PresignExpires(o.Expires))
	if err != nil {
		return "", mapError("sign_get_url", p, err)
	}
	if res == nil {
		return "", fs.WrapPathError("sign_get_url", p, fmt.Errorf("alioss: empty presign response"))
	}
	return replaceOriginWithCDN(res.URL, o.CDNDomain, d.config.UsePathStyle, d.config.BucketName)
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
	req := &oss.PutObjectRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(key),
	}
	if o.ContentType != "" {
		req.ContentType = oss.Ptr(o.ContentType)
	}
	if o.ContentDisposition != "" {
		req.ContentDisposition = oss.Ptr(o.ContentDisposition)
	}

	res, err := d.client.Presign(ctx, req, oss.PresignExpires(o.Expires))
	if err != nil {
		return "", mapError("sign_put_url", p, err)
	}
	if res == nil {
		return "", fs.WrapPathError("sign_put_url", p, fmt.Errorf("alioss: empty presign response"))
	}
	return res.URL, nil
}

func (d *Driver) ParsePath(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("alioss: invalid url %q: %w", rawURL, fs.ErrInvalidArgument)
	}
	rawPath := strings.TrimPrefix(u.Path, "/")
	if d.config.UsePathStyle && d.config.BucketName != "" {
		if rawPath == d.config.BucketName {
			rawPath = ""
		} else if strings.HasPrefix(rawPath, d.config.BucketName+"/") {
			rawPath = strings.TrimPrefix(rawPath, d.config.BucketName+"/")
		}
	}
	logical, ok := d.scope.FromBackend(rawPath)
	if !ok {
		return "", fmt.Errorf("alioss: url %q outside SubPath scope: %w", rawURL, fs.ErrInvalidArgument)
	}
	return logical, nil
}
