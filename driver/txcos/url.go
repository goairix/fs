package txcos

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // COS PostObject 表单策略签名协议要求 HMAC-SHA1/SHA1
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/goairix/fs/v2"
	"github.com/tencentyun/cos-go-sdk-v5"
)

var (
	_ fs.URLResolver      = (*Driver)(nil)
	_ fs.URLSigner        = (*Driver)(nil)
	_ fs.PostPolicySigner = (*Driver)(nil)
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
	var presignOpt any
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
	var presignOpt any
	if len(h) > 0 || len(q) > 0 {
		opt := &cos.PresignedURLOptions{}
		if len(h) > 0 {
			opt.Header = &h
		}
		if len(q) > 0 {
			opt.Query = &q
		}
		presignOpt = opt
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

func (d *Driver) bucketNameFromHost() string {
	host := d.bucketURL.Hostname()
	if idx := strings.Index(host, ".cos."); idx > 0 {
		return host[:idx]
	}
	return ""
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
	if d.config.SecretID == "" || d.config.SecretKey == "" {
		return nil, fs.WrapPathError("sign_post_policy", p, fmt.Errorf("txcos: missing credentials for post policy: %w", fs.ErrPermission))
	}

	targetURL := strings.TrimRight(d.bucketURL.String(), "/")
	if o.CDNDomain != "" {
		cdn, perr := url.Parse(strings.TrimRight(o.CDNDomain, "/"))
		if perr != nil || cdn.Scheme == "" || cdn.Host == "" {
			return nil, fs.WrapPathError("sign_post_policy", p, fmt.Errorf("txcos: invalid CDN domain %q: %w", o.CDNDomain, fs.ErrInvalidArgument))
		}
		targetURL = strings.TrimRight(o.CDNDomain, "/")
	}

	now := time.Now().UTC()
	expiresAt := now.Add(o.Expires)
	keyTime := fmt.Sprintf("%d;%d", now.Unix(), expiresAt.Unix())

	conditions := []any{
		map[string]string{"q-sign-algorithm": "sha1"},
		map[string]string{"q-ak": d.config.SecretID},
		map[string]string{"q-key-time": keyTime},
		map[string]string{"q-sign-time": keyTime},
		map[string]string{"key": key},
	}
	if bucket := d.bucketNameFromHost(); bucket != "" {
		conditions = append(conditions, map[string]string{"bucket": bucket})
	}
	if d.config.SessionToken != "" {
		conditions = append(conditions, map[string]string{"x-cos-security-token": d.config.SessionToken})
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
		conditions = append(conditions, map[string]string{"x-cos-meta-" + k: meta[k]})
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

	signKeyMAC := hmac.New(sha1.New, []byte(d.config.SecretKey))
	_, _ = signKeyMAC.Write([]byte(keyTime))
	signKey := hex.EncodeToString(signKeyMAC.Sum(nil))

	policyDigest := sha1.Sum(rawPolicy) //nolint:gosec // COS PostObject 规范要求对原始 policy JSON 计算 SHA1
	stringToSign := hex.EncodeToString(policyDigest[:])

	sigMAC := hmac.New(sha1.New, []byte(signKey))
	_, _ = sigMAC.Write([]byte(stringToSign))
	signature := hex.EncodeToString(sigMAC.Sum(nil))

	fields := map[string]string{
		"key":              key,
		"policy":           encodedPolicy,
		"q-sign-algorithm": "sha1",
		"q-ak":             d.config.SecretID,
		"q-key-time":       keyTime,
		"q-sign-time":      keyTime,
		"q-signature":      signature,
	}
	if d.config.SessionToken != "" {
		fields["x-cos-security-token"] = d.config.SessionToken
	}
	if o.ContentType != "" {
		fields["Content-Type"] = o.ContentType
	}
	for _, k := range metaKeys {
		fields["x-cos-meta-"+k] = meta[k]
	}

	return &fs.PostPolicy{
		URL:       targetURL,
		Method:    "POST",
		Fields:    fields,
		ExpiresAt: expiresAt,
	}, nil
}
