package hwobs

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // OBS PostObject 表单策略签名协议要求 HMAC-SHA1
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/goairix/fs/v2"
	"github.com/huaweicloud/huaweicloud-sdk-go-obs/obs"
)

var (
	_ fs.URLResolver      = (*Driver)(nil)
	_ fs.URLSigner        = (*Driver)(nil)
	_ fs.PostPolicySigner = (*Driver)(nil)
)

func (d *Driver) endpointURL() string {
	raw := strings.TrimRight(d.config.Endpoint, "/")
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
		return "", fmt.Errorf("hwobs: invalid CDN domain %q: %w", cdnDomain, fs.ErrInvalidArgument)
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
	expires := int(o.Expires.Seconds())
	if expires <= 0 {
		expires = 1
	}

	input := &obs.CreateSignedUrlInput{
		Method:  obs.HttpMethodGet,
		Bucket:  d.config.BucketName,
		Key:     key,
		Expires: expires,
	}
	queryParams := make(map[string]string)
	if o.ContentDisposition != "" {
		queryParams["response-content-disposition"] = o.ContentDisposition
	}
	if o.ContentType != "" {
		queryParams["response-content-type"] = o.ContentType
	}
	if len(queryParams) > 0 {
		input.QueryParams = queryParams
	}

	out, err := d.client.CreateSignedUrl(input)
	if err != nil {
		return "", mapError("sign_get_url", p, err)
	}
	if out == nil {
		return "", fs.WrapPathError("sign_get_url", p, fmt.Errorf("hwobs: empty signed url response"))
	}
	return replaceOriginWithCDN(out.SignedUrl, o.CDNDomain, d.config.UsePathStyle, d.config.BucketName)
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
	expires := int(o.Expires.Seconds())
	if expires <= 0 {
		expires = 1
	}

	input := &obs.CreateSignedUrlInput{
		Method:  obs.HttpMethodPut,
		Bucket:  d.config.BucketName,
		Key:     key,
		Expires: expires,
	}
	headers := make(map[string]string)
	if o.ContentType != "" {
		headers["Content-Type"] = o.ContentType
	}
	if o.ContentDisposition != "" {
		headers["Content-Disposition"] = o.ContentDisposition
	}
	if len(headers) > 0 {
		input.Headers = headers
	}

	out, err := d.client.CreateSignedUrl(input)
	if err != nil {
		return "", mapError("sign_put_url", p, err)
	}
	if out == nil {
		return "", fs.WrapPathError("sign_put_url", p, fmt.Errorf("hwobs: empty signed url response"))
	}
	return out.SignedUrl, nil
}

func (d *Driver) ParsePath(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("hwobs: invalid url %q: %w", rawURL, fs.ErrInvalidArgument)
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
		return "", fmt.Errorf("hwobs: url %q outside SubPath scope: %w", rawURL, fs.ErrInvalidArgument)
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
	if d.config.AccessKeyID == "" || d.config.SecretAccessKey == "" {
		return nil, fs.WrapPathError("sign_post_policy", p, fmt.Errorf("hwobs: missing credentials for post policy: %w", fs.ErrPermission))
	}

	targetURL := d.endpointURL()
	if o.CDNDomain != "" {
		cdn, perr := url.Parse(strings.TrimRight(o.CDNDomain, "/"))
		if perr != nil || cdn.Scheme == "" || cdn.Host == "" {
			return nil, fs.WrapPathError("sign_post_policy", p, fmt.Errorf("hwobs: invalid CDN domain %q: %w", o.CDNDomain, fs.ErrInvalidArgument))
		}
		targetURL = strings.TrimRight(o.CDNDomain, "/")
	}

	expiresAt := time.Now().UTC().Add(o.Expires)
	conditions := []any{
		map[string]string{"bucket": d.config.BucketName},
		map[string]string{"key": key},
	}
	if d.config.SecurityToken != "" {
		conditions = append(conditions, map[string]string{"x-obs-security-token": d.config.SecurityToken})
	}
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
		conditions = append(conditions, map[string]string{"x-obs-meta-" + k: meta[k]})
	}

	policyDoc := struct {
		Expiration string `json:"expiration"`
		Conditions []any  `json:"conditions"`
	}{
		Expiration: expiresAt.Format("2006-01-02T15:04:05.000Z"),
		Conditions: conditions,
	}
	rawPolicy, err := json.Marshal(policyDoc)
	if err != nil {
		return nil, fs.WrapPathError("sign_post_policy", p, err)
	}
	encodedPolicy := base64.StdEncoding.EncodeToString(rawPolicy)

	mac := hmac.New(sha1.New, []byte(d.config.SecretAccessKey))
	_, _ = mac.Write([]byte(encodedPolicy))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	fields := map[string]string{
		"AccessKeyId": d.config.AccessKeyID,
		"key":         key,
		"policy":      encodedPolicy,
		"signature":   signature,
	}
	if d.config.SecurityToken != "" {
		fields["x-obs-security-token"] = d.config.SecurityToken
	}
	if o.ContentType != "" {
		fields["Content-Type"] = o.ContentType
	}
	for _, k := range metaKeys {
		fields["x-obs-meta-"+k] = meta[k]
	}

	return &fs.PostPolicy{
		URL:       targetURL,
		Method:    "POST",
		Fields:    fields,
		ExpiresAt: expiresAt,
	}, nil
}
