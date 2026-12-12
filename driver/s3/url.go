package s3

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/goairix/fs/v2"
)

var (
	_ fs.URLResolver      = (*Driver)(nil)
	_ fs.URLSigner        = (*Driver)(nil)
	_ fs.PostPolicySigner = (*Driver)(nil)
)

func (d *Driver) endpointURL() string {
	raw := strings.TrimRight(d.config.Endpoint, "/")
	if raw == "" {
		if d.config.Region != "" {
			raw = fmt.Sprintf("s3.%s.amazonaws.com", d.config.Region)
		} else {
			raw = "s3.amazonaws.com"
		}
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
		return "", fmt.Errorf("s3: invalid CDN domain %q: %w", cdnDomain, fs.ErrInvalidArgument)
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
	input := &s3.GetObjectInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(key),
	}
	if o.ContentDisposition != "" {
		input.ResponseContentDisposition = aws.String(o.ContentDisposition)
	}
	if o.ContentType != "" {
		input.ResponseContentType = aws.String(o.ContentType)
	}

	res, err := d.presigner.PresignGetObject(ctx, input, func(po *s3.PresignOptions) {
		po.Expires = o.Expires
	})
	if err != nil {
		return "", mapError("sign_get_url", p, err)
	}
	if res == nil {
		return "", fs.WrapPathError("sign_get_url", p, fmt.Errorf("s3: empty presign response"))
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
	input := &s3.PutObjectInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(key),
	}
	if o.ContentType != "" {
		input.ContentType = aws.String(o.ContentType)
	}
	if o.ContentDisposition != "" {
		input.ContentDisposition = aws.String(o.ContentDisposition)
	}

	res, err := d.presigner.PresignPutObject(ctx, input, func(po *s3.PresignOptions) {
		po.Expires = o.Expires
	})
	if err != nil {
		return "", mapError("sign_put_url", p, err)
	}
	if res == nil {
		return "", fs.WrapPathError("sign_put_url", p, fmt.Errorf("s3: empty presign response"))
	}
	return res.URL, nil
}

func (d *Driver) ParsePath(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("s3: invalid url %q: %w", rawURL, fs.ErrInvalidArgument)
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
		return "", fmt.Errorf("s3: url %q outside SubPath scope: %w", rawURL, fs.ErrInvalidArgument)
	}
	return logical, nil
}

func (d *Driver) SignPostPolicy(ctx context.Context, p string, opts ...fs.PostPolicyOption) (*fs.PostPolicy, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("sign_post_policy", p); err != nil {
		return nil, err
	}
	o := fs.ApplyPostPolicyOptions(opts...)
	meta, err := fs.ValidatePostPolicyOptions(o)
	if err != nil {
		return nil, fs.WrapPathError("sign_post_policy", p, err)
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return nil, fs.WrapPathError("sign_post_policy", p, err)
	}
	logical, _ := d.scope.FromBackend(key)
	if logical == "" {
		return nil, fs.WrapPathError("sign_post_policy", p, fs.ErrInvalidPath)
	}
	var cdnBase string
	if o.CDNDomain != "" {
		cdn, perr := url.Parse(strings.TrimRight(o.CDNDomain, "/"))
		if perr != nil || cdn.Scheme == "" || cdn.Host == "" {
			return nil, fs.WrapPathError("sign_post_policy", p, fmt.Errorf("s3: invalid CDN domain %q: %w", o.CDNDomain, fs.ErrInvalidArgument))
		}
		cdnBase = strings.TrimRight(o.CDNDomain, "/")
	}

	var conditions []any
	if o.HasContentLength {
		conditions = append(conditions, []any{"content-length-range", o.ContentLengthMin, o.ContentLengthMax})
	}
	if o.ContentType != "" {
		conditions = append(conditions, map[string]string{"Content-Type": o.ContentType})
	} else if o.ContentTypePrefix != "" {
		conditions = append(conditions, []any{"starts-with", "$Content-Type", o.ContentTypePrefix})
	}

	metaKeys := make([]string, 0, len(meta))
	for k := range meta {
		metaKeys = append(metaKeys, k)
	}
	sort.Strings(metaKeys)
	for _, k := range metaKeys {
		conditions = append(conditions, map[string]string{"x-amz-meta-" + k: meta[k]})
	}

	expiresAt := time.Now().UTC().Add(o.Expires)
	res, err := d.presigner.PresignPostObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(key),
	}, func(po *s3.PresignPostOptions) {
		po.Expires = o.Expires
		po.Conditions = conditions
	})
	if err != nil {
		return nil, mapError("sign_post_policy", p, err)
	}
	if res == nil {
		return nil, fs.WrapPathError("sign_post_policy", p, fmt.Errorf("s3: empty presign post response"))
	}

	targetURL := res.URL
	if cdnBase != "" {
		targetURL = cdnBase
	}

	fields := make(map[string]string, len(res.Values)+len(meta)+1)
	for k, v := range res.Values {
		fields[k] = v
	}
	if o.ContentType != "" {
		fields["Content-Type"] = o.ContentType
	}
	for _, k := range metaKeys {
		fields["x-amz-meta-"+k] = meta[k]
	}

	return &fs.PostPolicy{
		URL:       targetURL,
		Method:    "POST",
		Fields:    fields,
		ExpiresAt: expiresAt,
	}, nil
}
