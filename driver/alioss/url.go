package alioss

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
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

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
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

	creds, err := d.credsProvider.GetCredentials(ctx)
	if err != nil {
		return nil, fs.WrapPathError("sign_post_policy", p, err)
	}
	if creds.AccessKeyID == "" || creds.AccessKeySecret == "" {
		return nil, fs.WrapPathError("sign_post_policy", p, fmt.Errorf("alioss: missing credentials for post policy: %w", fs.ErrPermission))
	}

	targetURL := d.endpointURL()
	if o.CDNDomain != "" {
		cdn, perr := url.Parse(strings.TrimRight(o.CDNDomain, "/"))
		if perr != nil || cdn.Scheme == "" || cdn.Host == "" {
			return nil, fs.WrapPathError("sign_post_policy", p, fmt.Errorf("alioss: invalid CDN domain %q: %w", o.CDNDomain, fs.ErrInvalidArgument))
		}
		targetURL = strings.TrimRight(o.CDNDomain, "/")
	}

	now := time.Now().UTC()
	expiresAt := now.Add(o.Expires)
	dateStr := now.Format("20060102")
	isoDate := now.Format("20060102T150405Z")
	credential := fmt.Sprintf("%s/%s/%s/oss/aliyun_v4_request", creds.AccessKeyID, dateStr, d.config.Region)

	conditions := []any{
		map[string]string{"bucket": d.config.BucketName},
		map[string]string{"key": key},
		map[string]string{"x-oss-signature-version": "OSS4-HMAC-SHA256"},
		map[string]string{"x-oss-credential": credential},
		map[string]string{"x-oss-date": isoDate},
	}
	if creds.SecurityToken != "" {
		conditions = append(conditions, map[string]string{"x-oss-security-token": creds.SecurityToken})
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
		conditions = append(conditions, map[string]string{"x-oss-meta-" + k: meta[k]})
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

	kDate := hmacSHA256([]byte("aliyun_v4"+creds.AccessKeySecret), dateStr)
	kRegion := hmacSHA256(kDate, d.config.Region)
	kService := hmacSHA256(kRegion, "oss")
	kSigning := hmacSHA256(kService, "aliyun_v4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, encodedPolicy))

	fields := map[string]string{
		"key":                     key,
		"policy":                  encodedPolicy,
		"x-oss-signature-version": "OSS4-HMAC-SHA256",
		"x-oss-credential":        credential,
		"x-oss-date":              isoDate,
		"x-oss-signature":         signature,
	}
	if creds.SecurityToken != "" {
		fields["x-oss-security-token"] = creds.SecurityToken
	}
	if o.ContentType != "" {
		fields["Content-Type"] = o.ContentType
	}
	for _, k := range metaKeys {
		fields["x-oss-meta-"+k] = meta[k]
	}

	return &fs.PostPolicy{
		URL:       targetURL,
		Method:    "POST",
		Fields:    fields,
		ExpiresAt: expiresAt,
	}, nil
}
